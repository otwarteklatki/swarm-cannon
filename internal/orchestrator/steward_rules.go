package orchestrator

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"github.com/otwarteklatki/swarm-cannon/internal/agents"
	"github.com/otwarteklatki/swarm-cannon/internal/config"
	"github.com/otwarteklatki/swarm-cannon/internal/domain"
)

// This file is where the UX steward's placement rules are kept and how a
// firing reads them. Each accepted audit replaces the whole set; every
// firing that carries the rules reads the file afresh, so a set replaced
// mid-run reaches the next firing. The set is guidance an agent wrote: it
// only ever becomes a section of a prompt, never one of the run's rules
// files and never a part of the rules gate.

// PlacementRulesFileName is the stored set, in the ux directory of the
// repository's state directory, so it outlives runs.
const PlacementRulesFileName = "placement-rules.json"

// placementRulesSchema is the version of the file's layout.
const placementRulesSchema = 1

// PlacementRulesPath is where the set of the repository whose state
// directory is stateDir is kept.
func PlacementRulesPath(stateDir string) string {
	return filepath.Join(stateDir, UXDirName, PlacementRulesFileName)
}

// PlacementRulesFile is the stored set and the audit that wrote it.
type PlacementRulesFile struct {
	// Schema is the layout version.
	Schema int `json:"schema"`
	// UpdatedAt is when the set was stored.
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	// Run, Audit and Commit say which audit of which run wrote it, of
	// which commit.
	Run    domain.RunID `json:"run,omitempty"`
	Audit  int          `json:"audit,omitempty"`
	Commit string       `json:"commit,omitempty"`
	// Rules is the set; empty is a valid set.
	Rules []domain.UXRule `json:"rules"`
}

// LoadPlacementRules reads the stored set. A file that is not there is an
// empty set. The file is sc's own, but a person can edit it, so what is
// read is cleaned with f and held to the bounds an audit is held to
// ([agents.CleanPlacementRules], [agents.PlacementRulesProblems]); a set
// that breaks one is an error, never a set that is cut down.
func LoadPlacementRules(path string, f *agents.SecretFilter) (PlacementRulesFile, error) {
	data, err := os.ReadFile(path) //nolint:gosec // sc's own state file
	if errors.Is(err, os.ErrNotExist) {
		return PlacementRulesFile{Schema: placementRulesSchema}, nil
	}
	if err != nil {
		return PlacementRulesFile{}, err
	}
	var file PlacementRulesFile
	if err := json.Unmarshal(data, &file); err != nil {
		return PlacementRulesFile{}, fmt.Errorf("%s: %w", path, err)
	}
	file.Rules = agents.CleanPlacementRules(f, file.Rules)
	if problems := agents.PlacementRulesProblems(file.Rules); len(problems) > 0 {
		return PlacementRulesFile{}, fmt.Errorf("%s: %w", path, errors.Join(problems...))
	}
	file.Schema = placementRulesSchema
	return file, nil
}

// SavePlacementRules replaces the stored set atomically: a firing reading
// it at the same moment sees the old set or the new one, never a mix.
func SavePlacementRules(path string, file PlacementRulesFile) error {
	file.Schema = placementRulesSchema
	if file.Rules == nil {
		file.Rules = []domain.UXRule{}
	}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), runDirPerm); err != nil {
		return err
	}
	return config.WriteAtomic(path, append(data, '\n'), runFilePerm)
}

// PlacementRuleReader reads the stored set for every firing that carries
// it. Obtain one with [NewPlacementRuleReader]; a nil reader reads no rules,
// which is a run with the steward off. Safe for concurrent use.
type PlacementRuleReader struct {
	path   string
	filter *agents.SecretFilter
	warn   func(message string, err error)

	mu      sync.Mutex
	lastErr string
}

// NewPlacementRuleReader reads the set at path, cleaning it with filter.
// warn hears about a file that cannot be used, once per distinct problem.
func NewPlacementRuleReader(path string, filter *agents.SecretFilter, warn func(message string, err error)) *PlacementRuleReader {
	return &PlacementRuleReader{path: path, filter: filter, warn: warn}
}

// Path is the file the reader reads; empty for a nil reader.
func (r *PlacementRuleReader) Path() string {
	if r == nil {
		return ""
	}
	return r.path
}

// Rules is the stored set as it is on disk now. A file that cannot be read,
// or holds a set that breaks a bound, is reported and read as no rules:
// the prompts go without them rather than the firing failing.
func (r *PlacementRuleReader) Rules() []domain.UXRule {
	if r == nil {
		return nil
	}
	file, err := LoadPlacementRules(r.path, r.filter)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	r.mu.Lock()
	report := msg != "" && msg != r.lastErr
	r.lastErr = msg
	r.mu.Unlock()
	if report && r.warn != nil {
		r.warn("could not use the UX placement rules; no prompt carries them until the file is fixed or an audit replaces it", err)
	}
	if err != nil {
		return nil
	}
	return file.Rules
}

// PlacementRulesStatus is the stored set in numbers, for `sc status`.
type PlacementRulesStatus struct {
	// Count is how many rules are stored.
	Count int `json:"count"`
	// Path is the file they are stored in.
	Path string `json:"path"`
	// Err says why the file cannot be used; the prompts then carry none.
	Err string `json:"err,omitempty"`
}

// WithPlacementRules folds the stored set into the vitals; a nil reader
// (the steward is off) leaves them as they were.
func (v RunVitals) WithPlacementRules(r *PlacementRuleReader) RunVitals {
	if r == nil {
		return v
	}
	st := PlacementRulesStatus{Path: r.path}
	file, err := LoadPlacementRules(r.path, r.filter)
	if err != nil {
		st.Err = err.Error()
	}
	st.Count = len(file.Rules)
	v.PlacementRules = &st
	return v
}

// PlacementRulesLine says how many placement rules the prompts carry and
// where they are kept; empty for a run with the steward off.
func (v RunVitals) PlacementRulesLine() string {
	p := v.PlacementRules
	switch {
	case p == nil:
		return ""
	case p.Err != "":
		return "placement rules: none in use, the file cannot be used (" + p.Err + ")"
	case p.Count == 0:
		return "placement rules: none stored yet (" + p.Path + ")"
	case p.Count == 1:
		return "placement rules: 1 rule stored in " + p.Path
	default:
		return "placement rules: " + strconv.Itoa(p.Count) + " rules stored in " + p.Path
	}
}
