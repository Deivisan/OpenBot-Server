package skills

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// LearningMode is the skill-learning mode (skill-learning-v1.ts).
type LearningMode string

const (
	ModeAutomatic LearningMode = "automatic"
	ModeAsk       LearningMode = "ask"
	ModeOff       LearningMode = "off"
)

// DefaultLearningMode is the mode when no preference was ever saved.
const DefaultLearningMode = ModeAutomatic

// LearningModes returns the modes the update route accepts, in codec order.
func LearningModes() []string {
	return []string{string(ModeAutomatic), string(ModeAsk), string(ModeOff)}
}

// ValidLearningMode reports whether mode is a known learning mode.
func ValidLearningMode(mode string) bool {
	switch LearningMode(mode) {
	case ModeAutomatic, ModeAsk, ModeOff:
		return true
	}
	return false
}

// LearningPreference is the saved skill-learning preference.
type LearningPreference struct {
	Mode LearningMode `json:"mode"`
}

// LearningSnapshot is the settings-route answer: the mode plus the
// accepted choices (skill-learning-v1.ts).
type LearningSnapshot struct {
	Mode    string   `json:"mode"`
	Choices []string `json:"choices"`
}

type learningFile struct {
	Version int          `json:"version"`
	Mode    LearningMode `json:"mode"`
}

// LearningStore is the skill-learning preference, a JSON file
// (<userData>/openbot-skill-learning-v1.json,
// skill-learning-preference-store.ts). The file is the state: Load reads
// it on demand, Set writes it atomically. A missing, unparsable or
// wrong-shaped file reads as the default mode, as in the Bun store.
type LearningStore struct {
	Path string
}

// Load returns the saved preference, or the default when none was saved.
func (s *LearningStore) Load() (LearningPreference, error) {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return LearningPreference{Mode: DefaultLearningMode}, nil
		}
		return LearningPreference{}, errIO(err)
	}
	var f learningFile
	if err := json.Unmarshal(data, &f); err != nil {
		return LearningPreference{Mode: DefaultLearningMode}, nil
	}
	if f.Version != 1 || !ValidLearningMode(string(f.Mode)) {
		return LearningPreference{Mode: DefaultLearningMode}, nil
	}
	return LearningPreference{Mode: f.Mode}, nil
}

// Set saves a new mode and returns it.
func (s *LearningStore) Set(mode LearningMode) (LearningPreference, error) {
	if !ValidLearningMode(string(mode)) {
		return LearningPreference{}, errInvalid("invalid skill-learning mode")
	}
	data, err := json.Marshal(learningFile{Version: 1, Mode: mode})
	if err != nil {
		return LearningPreference{}, errIO(err)
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return LearningPreference{}, errIO(err)
	}
	if err := writeFileAtomic(s.Path, data, 0o644); err != nil {
		return LearningPreference{}, err
	}
	return LearningPreference{Mode: mode}, nil
}

// Snapshot returns the settings-route answer.
func (s *LearningStore) Snapshot() (LearningSnapshot, error) {
	pref, err := s.Load()
	if err != nil {
		return LearningSnapshot{}, err
	}
	return LearningSnapshot{Mode: string(pref.Mode), Choices: LearningModes()}, nil
}

// Suggestion is one saved skill suggestion (agentId + messageId).
type Suggestion struct {
	AgentID   string `json:"agentId"`
	MessageID string `json:"messageId"`
}

type suggestionsFile struct {
	Version int          `json:"version"`
	Saved   []Suggestion `json:"saved"`
}

// SuggestionStore records which skill suggestions were saved
// (skill-learning-v1.ts save route, {saved: bool}). The file is
// <userData>/openbot-skill-suggestions-v1.json. Save is idempotent:
// the first save of an (agentId, messageId) pair returns true, a
// repeat returns false.
type SuggestionStore struct {
	Path string
}

func (s *SuggestionStore) load() ([]Suggestion, error) {
	data, err := os.ReadFile(s.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, errIO(err)
	}
	var f suggestionsFile
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, errInvalid("skill suggestions file is corrupt")
	}
	if f.Version != 1 {
		return nil, errInvalid("unsupported skill suggestions version")
	}
	return f.Saved, nil
}

func (s *SuggestionStore) saveAll(saved []Suggestion) error {
	data, err := json.Marshal(suggestionsFile{Version: 1, Saved: saved})
	if err != nil {
		return errIO(err)
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o700); err != nil {
		return errIO(err)
	}
	return writeFileAtomic(s.Path, data, 0o600)
}

// Save records a suggestion. It returns true on the first save of the
// pair, false when it was already saved.
func (s *SuggestionStore) Save(agentID, messageID string) (bool, error) {
	if !validIdentifier(agentID) || !validIdentifier(messageID) {
		return false, errInvalid("agentId and messageId must be identifiers")
	}
	saved, err := s.load()
	if err != nil {
		return false, err
	}
	for _, sg := range saved {
		if sg.AgentID == agentID && sg.MessageID == messageID {
			return false, nil
		}
	}
	saved = append(saved, Suggestion{AgentID: agentID, MessageID: messageID})
	if err := s.saveAll(saved); err != nil {
		return false, err
	}
	return true, nil
}

// Saved reports whether a suggestion was already saved.
func (s *SuggestionStore) Saved(agentID, messageID string) (bool, error) {
	saved, err := s.load()
	if err != nil {
		return false, err
	}
	for _, sg := range saved {
		if sg.AgentID == agentID && sg.MessageID == messageID {
			return true, nil
		}
	}
	return false, nil
}
