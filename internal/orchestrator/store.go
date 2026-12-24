package orchestrator

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var ErrNotFound = errors.New("deploy not found")

// Store persists deploy jobs so status survives a server restart.
type Store struct{ dir string }

func NewStore(dir string) (*Store, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

func (s *Store) path(clusterID string) string {
	return filepath.Join(s.dir, clusterID+".json")
}

func (s *Store) Save(d *Deploy) error {
	data, err := json.MarshalIndent(d, "", "    ")
	if err != nil {
		return err
	}
	tmp := s.path(d.ClusterID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.path(d.ClusterID))
}

// Delete removes a cluster's persisted deploy record. Used when a deploy aborts
// before it starts driving nodes (e.g. the shared PXE default is locked), so a
// ghost "pending" job isn't left on disk.
func (s *Store) Delete(clusterID string) error {
	if err := os.Remove(s.path(clusterID)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// setReadyPath/SaveSetReady/LoadSetReady persist the operator's set_ready input
// per cluster, so the external-network config is remembered and pre-filled on a
// later reimage (and survives a server restart) rather than re-entered.
func (s *Store) setReadyPath(clusterID string) string {
	return filepath.Join(s.dir, clusterID+".setready.json")
}

func (s *Store) SaveSetReady(clusterID string, in SetReadyInput) error {
	data, err := json.MarshalIndent(in, "", "    ")
	if err != nil {
		return err
	}
	tmp := s.setReadyPath(clusterID) + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, s.setReadyPath(clusterID))
}

func (s *Store) LoadSetReady(clusterID string) (SetReadyInput, bool) {
	data, err := os.ReadFile(s.setReadyPath(clusterID))
	if err != nil {
		return SetReadyInput{}, false
	}
	var in SetReadyInput
	if err := json.Unmarshal(data, &in); err != nil {
		return SetReadyInput{}, false
	}
	return in, true
}

func (s *Store) Load(clusterID string) (*Deploy, error) {
	data, err := os.ReadFile(s.path(clusterID))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var d Deploy
	if err := json.Unmarshal(data, &d); err != nil {
		return nil, err
	}
	return &d, nil
}

// List returns the cluster ids that have a deploy record.
func (s *Store) List() ([]string, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".json") || strings.HasSuffix(name, ".setready.json") {
			continue
		}
		ids = append(ids, strings.TrimSuffix(name, ".json"))
	}
	return ids, nil
}
