package tool

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/qtopie/domour/ark/spi/security"
)

// Tool represents a custom tool definition that can be registered by other modules.
type Tool struct {
	Name             string
	Description      string
	Parameters       string // Optional JSON parameters schema (raw JSON string)
	Sensitivity      security.SensitivityLevel
	RiskLevel        security.RiskLevel
	RequiresApproval bool
	SourceID         string
	Act              func(ctx context.Context, input map[string]interface{}) (string, error)
}

var (
	mu           sync.Mutex
	tools        []Tool
	securityGate security.SecurityGate
)

// SetSecurityGate registers the unified SecurityGate used before invoking sensitive public tools.
func SetSecurityGate(g security.SecurityGate) {
	mu.Lock()
	defer mu.Unlock()
	securityGate = g
}

// GetSecurityGate returns the active SecurityGate, or nil if none is registered.
func GetSecurityGate() security.SecurityGate {
	mu.Lock()
	defer mu.Unlock()
	return securityGate
}

// Register registers a public tool. If a tool with the same Name already exists, it is replaced.
func Register(t Tool) {
	mu.Lock()
	defer mu.Unlock()
	for i, existing := range tools {
		if existing.Name == t.Name {
			tools[i] = t
			return
		}
	}
	tools = append(tools, t)
}

// List returns all registered public tools.
func List() []Tool {
	mu.Lock()
	defer mu.Unlock()
	out := make([]Tool, len(tools))
	copy(out, tools)
	return out
}

// Get finds a registered tool by its name.
func Get(name string) (Tool, bool) {
	mu.Lock()
	defer mu.Unlock()
	for _, t := range tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// Unregister removes a registered tool by its name.
func Unregister(name string) bool {
	mu.Lock()
	defer mu.Unlock()
	for i, t := range tools {
		if t.Name == name {
			tools = append(tools[:i], tools[i+1:]...)
			return true
		}
	}
	return false
}

// toolDef is a JSON-deserializable tool definition for loading from files.
// The Act field is omitted — tools loaded from disk have no Go function
// attached; they serve as definitions that tools registry can discover
// (e.g., for proxy-based execution).
type toolDef struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  string `json:"parameters,omitempty"`
}

// LoadFromDir scans a directory for .json tool definition files (non-recursive),
// parses each, and registers them via Register. Tools loaded from disk have no
// Act function — they serve as discoverable definitions only.
func LoadFromDir(dir string) ([]Tool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read tools dir %s: %w", dir, err)
	}

	var loaded []Tool
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if !strings.EqualFold(filepath.Ext(entry.Name()), ".json") {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return loaded, fmt.Errorf("read tool file %s: %w", path, err)
		}
		var def toolDef
		if err := json.Unmarshal(data, &def); err != nil {
			return loaded, fmt.Errorf("parse tool %s: %w", path, err)
		}
		if def.Name == "" {
			def.Name = strings.TrimSuffix(entry.Name(), ".json")
		}
		t := Tool{
			Name:        def.Name,
			Description: def.Description,
			Parameters:  def.Parameters,
		}
		Register(t)
		loaded = append(loaded, t)
	}
	return loaded, nil
}

// LoadFromDirs loads tools from multiple directories, merging and deduplicating
// by tool name. Directories are processed in order — when the same tool name
// appears in multiple directories, the last occurrence wins (higher priority).
// It returns the merged list and any errors encountered.
func LoadFromDirs(dirs ...string) ([]Tool, error) {
	seen := make(map[string]int) // tool name -> index in merged
	var merged []Tool
	var errs []error

	for _, dir := range dirs {
		loaded, err := LoadFromDir(dir)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", dir, err))
			continue
		}
		for _, t := range loaded {
			if idx, ok := seen[t.Name]; ok {
				merged[idx] = t // override: later wins
			} else {
				seen[t.Name] = len(merged)
				merged = append(merged, t)
			}
		}
	}

	if len(errs) > 0 {
		return merged, fmt.Errorf("errors loading tools: %v", errs)
	}
	return merged, nil
}
