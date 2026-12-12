package core

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/BxiiDN/AllClouds/engine/internal/secret"
)

// secureStorage implements rclone's config.Storage. Every section (one per
// account) is kept in memory and persisted as its own DPAPI encrypted file,
// so OAuth tokens refreshed by rclone are saved encrypted and never appear
// in plaintext on disk or in logs.
type secureStorage struct {
	dir string
	mu  sync.Mutex
	sec map[string]map[string]string
}

func newSecureStorage(dir string) *secureStorage {
	return &secureStorage{dir: dir, sec: map[string]map[string]string{}}
}

func (s *secureStorage) file(section string) string {
	return filepath.Join(s.dir, section+".bin")
}

// Load reads all encrypted sections.
func (s *secureStorage) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return err
	}
	ents, err := os.ReadDir(s.dir)
	if err != nil {
		return err
	}
	for _, e := range ents {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".bin") {
			continue
		}
		b, err := secret.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			return errors.New("cannot decrypt stored credentials for " + strings.TrimSuffix(name, ".bin"))
		}
		m := map[string]string{}
		if err := json.Unmarshal(b, &m); err != nil {
			return err
		}
		s.sec[strings.TrimSuffix(name, ".bin")] = m
	}
	return nil
}

// Save writes every section encrypted.
func (s *secureStorage) Save() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for name, m := range s.sec {
		b, err := json.Marshal(m)
		if err != nil {
			return err
		}
		if err := secret.WriteFile(s.file(name), b); err != nil {
			return err
		}
	}
	return nil
}

func (s *secureStorage) GetSectionList() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.sec))
	for k := range s.sec {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *secureStorage) HasSection(section string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.sec[section]
	return ok
}

func (s *secureStorage) DeleteSection(section string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sec, section)
	_ = os.Remove(s.file(section))
}

func (s *secureStorage) GetKeyList(section string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for k := range s.sec[section] {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *secureStorage) GetValue(section, key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sec[section][key]
	return v, ok
}

func (s *secureStorage) SetValue(section, key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sec[section] == nil {
		s.sec[section] = map[string]string{}
	}
	s.sec[section][key] = value
}

func (s *secureStorage) DeleteKey(section, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sec[section][key]; !ok {
		return false
	}
	delete(s.sec[section], key)
	return true
}

// Serialize is used by rclone for "config dump"; secrets are redacted.
func (s *secureStorage) Serialize() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	red := map[string]map[string]string{}
	for name, m := range s.sec {
		r := map[string]string{}
		for k, v := range m {
			if k == "token" || k == "cookie" || k == "client_secret" {
				v = "***"
			}
			r[k] = v
		}
		red[name] = r
	}
	b, err := json.Marshal(red)
	return string(b), err
}
