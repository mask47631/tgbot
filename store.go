package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
)

type persistedState struct {
	UpdateOffset int64      `json:"update_offset"`
	Pending      []*Pending `json:"pending"`
}

type Store struct {
	path string
	log  *slog.Logger
}

func NewStore(path string, log *slog.Logger) (*Store, error) {
	if path != "" {
		if dir := filepath.Dir(path); dir != "" && dir != "." {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				return nil, fmt.Errorf("create state dir: %w", err)
			}
		}
	}
	return &Store{path: path, log: log}, nil
}

func (s *Store) Load() (*persistedState, error) {
	st := &persistedState{}
	if s.path == "" {
		return st, nil
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, fmt.Errorf("read state file: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return st, nil
	}
	if err := json.Unmarshal(data, st); err != nil {
		return nil, fmt.Errorf("parse state file %s: %w", s.path, err)
	}
	return st, nil
}

func (s *Store) Save(st *persistedState) error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}
