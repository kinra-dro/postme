package main

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Request describes one HTTP request configuration.
type Request struct {
	URL         string            `json:"url"`
	Method      string            `json:"method"`
	Headers     map[string]string `json:"headers"`
	Body        string            `json:"body"`
	ContentType string            `json:"contentType"`     // json | form | raw | none
	Timeout     string            `json:"timeout,omitempty"` // Go duration string, e.g. "30s", "1m". Empty = default.
}

// HistoryEntry is a request + response summary.
type HistoryEntry struct {
	Request
	StatusCode int     `json:"status_code"`
	ElapsedMs  float64 `json:"elapsed_ms"`
	Timestamp  string  `json:"timestamp"`
}

const (
	envFile         = "env.json"
	historyFile     = "history.json"
	collectionsFile = "collections.json"
	configFile      = "config.json"
	maxHistory      = 1000
)

// State holds every piece of mutable runtime state for postme.
//
// No locks: the REPL executes commands serially on one goroutine, and
// repeat's workers only call the shared http.Client (itself concurrency-
// safe); they never read or write State directly.
type State struct {
	dir         string
	Env         map[string]string
	History     []HistoryEntry
	Collections map[string]Request
	Current     Request
	FormatMode  string // pretty | raw | compact
}

// stateDir returns the configuration directory:
// POSTME_HOME > $HOME/.postme > ./.postme
func stateDir() string {
	if d := os.Getenv("POSTME_HOME"); d != "" {
		return d
	}
	home, err := os.UserHomeDir()
	if err != nil {
		home = "."
	}
	return filepath.Join(home, ".postme")
}

// LoadState reads every JSON file under dir. Missing files are not errors.
func LoadState(dir string) *State {
	s := &State{
		dir:         dir,
		Env:         map[string]string{},
		History:     []HistoryEntry{},
		Collections: map[string]Request{},
		Current:     Request{Method: "GET", Headers: map[string]string{}, ContentType: "none"},
		FormatMode:  "pretty",
	}
	loadJSON(filepath.Join(dir, envFile), &s.Env)
	loadJSON(filepath.Join(dir, historyFile), &s.History)
	loadJSON(filepath.Join(dir, collectionsFile), &s.Collections)
	var cfg map[string]string
	if loadJSON(filepath.Join(dir, configFile), &cfg) == nil {
		if m, ok := cfg["format_mode"]; ok {
			s.FormatMode = m
		}
	}
	// Defensive fallback: loadJSON may have left maps nil on failure.
	if s.Env == nil {
		s.Env = map[string]string{}
	}
	if s.Collections == nil {
		s.Collections = map[string]Request{}
	}
	if s.Current.Headers == nil {
		s.Current.Headers = map[string]string{}
	}
	return s
}

// AddHistory prepends entry, truncates to maxHistory, and persists.
func (s *State) AddHistory(e HistoryEntry) {
	s.History = append([]HistoryEntry{e}, s.History...)
	if len(s.History) > maxHistory {
		s.History = s.History[:maxHistory]
	}
	s.saveHistory()
}

// Persistence helpers. Save errors are swallowed (matching v1 behaviour);
// the command still succeeds and the next save attempt may recover.
func (s *State) saveEnv()         { saveJSON(filepath.Join(s.dir, envFile), s.Env) }
func (s *State) saveHistory()     { saveJSON(filepath.Join(s.dir, historyFile), s.History) }
func (s *State) saveCollections() { saveJSON(filepath.Join(s.dir, collectionsFile), s.Collections) }
func (s *State) saveConfig() {
	saveJSON(filepath.Join(s.dir, configFile), map[string]string{"format_mode": s.FormatMode})
}

func loadJSON(path string, v any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err // includes IsNotExist; caller handles it as needed
	}
	return json.Unmarshal(data, v)
}

func saveJSON(path string, v any) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}
