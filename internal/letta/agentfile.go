package letta

import (
	"encoding/json"
	"errors"
	"fmt"
)

const AgentFileVersion = "tgbot-af/1.0"

// ExportedSkill is a non-secret skill entry in an .af file.
type ExportedSkill struct {
	Name    string `json:"name"`
	Summary string `json:"summary"`
	Content string `json:"content"`
	Enabled bool   `json:"enabled"`
}

// ExportedMemory is an approved long-term memory in an .af file.
type ExportedMemory struct {
	Scope   string   `json:"scope"`
	Content string   `json:"content"`
	Tags    []string `json:"tags,omitempty"`
}

// ExportedFolder is a knowledge-base folder with its text files.
type ExportedFolder struct {
	Name        string               `json:"name"`
	Description string               `json:"description,omitempty"`
	Files       []ExportedFolderFile `json:"files,omitempty"`
}

// ExportedFolderFile is a single text file inside an ExportedFolder.
type ExportedFolderFile struct {
	Name     string `json:"name"`
	MimeType string `json:"mime_type,omitempty"`
	Content  string `json:"content"`
}

// AgentFile mirrors Letta's .af serialization schema (letta/schemas/agent_file.py)
// for backing up, migrating, or cloning an agent's persona, blocks, rules,
// skills, memories, and knowledge-base folders. Secrets and sessions are NEVER included.
type AgentFile struct {
	Version    string           `json:"version"`
	Name       string           `json:"name"`
	Persona    string           `json:"persona"`
	Blocks     []Block          `json:"blocks"`
	ToolRules  []ToolRule       `json:"tool_rules,omitempty"`
	Skills     []string         `json:"skills,omitempty"`
	SkillItems []ExportedSkill  `json:"skill_items,omitempty"`
	Memories   []ExportedMemory `json:"memories,omitempty"`
	Folders    []ExportedFolder `json:"folders,omitempty"`
	SleepTime  *SleepTimeConfig `json:"sleep_time,omitempty"`
	ExportedAt string           `json:"exported_at"`
}

// MarshalAgentFile serializes an AgentFile to indented JSON (.af).
func MarshalAgentFile(af AgentFile) ([]byte, error) {
	if af.Version == "" {
		af.Version = AgentFileVersion
	}
	if af.Name == "" {
		return nil, errors.New("agent file name is required")
	}
	return json.MarshalIndent(af, "", "  ")
}

// UnmarshalAgentFile parses and validates a .af JSON payload.
func UnmarshalAgentFile(data []byte) (*AgentFile, error) {
	var af AgentFile
	if err := json.Unmarshal(data, &af); err != nil {
		return nil, fmt.Errorf("invalid .af json: %w", err)
	}
	if af.Version == "" || af.Name == "" {
		return nil, errors.New("invalid .af: missing version or name")
	}
	return &af, nil
}
