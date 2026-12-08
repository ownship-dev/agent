package balancer

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
)

// stateFile keeps each pool's port and config, so a restarted agent listens where the tunnel
// ingress still points. It holds pool keys, hence 0600.
type stateFile struct {
	path  string
	mu    sync.Mutex
	Pools map[string]savedPool `json:"pools"`
}

type savedPool struct {
	Port   int    `json:"port"`
	Config Config `json:"config"`
}

func loadState(path string) *stateFile {
	s := &stateFile{path: path, Pools: map[string]savedPool{}}
	if path == "" {
		return s
	}
	if data, err := os.ReadFile(path); err == nil {
		_ = json.Unmarshal(data, s)
	}
	if s.Pools == nil {
		s.Pools = map[string]savedPool{}
	}
	return s
}

func (s *stateFile) configs() []Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Config, 0, len(s.Pools))
	for _, p := range s.Pools {
		out = append(out, p.Config)
	}
	return out
}

func (s *stateFile) port(projectID string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.Pools[projectID]
	return p.Port, ok && p.Port > 0
}

// taken reports a port another project's pool has saved, even if not listening right now.
func (s *stateFile) taken(port int, projectID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, p := range s.Pools {
		if id != projectID && p.Port == port {
			return true
		}
	}
	return false
}

func (s *stateFile) put(cfg Config, port int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Pools[cfg.ProjectID] = savedPool{Port: port, Config: cfg}
	s.flush()
}

func (s *stateFile) remove(projectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.Pools, projectID)
	s.flush()
}

func (s *stateFile) flush() {
	if s.path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return
	}
	data, err := json.Marshal(s)
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}
