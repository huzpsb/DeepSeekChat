package model

import (
	"fmt"
	"strings"
)

// Gaslighting (a.k.a. looping) knobs: when enabled and the LAST running chat
// on the server ends, the server either spawns a fresh loop chat (prompt +
// base dir, auto-continue) or — when that chat never got a single assistant
// or tool message (the disk view of "the key ran out of money") — takes the
// dead-key action: run Command, or — when Command is empty — terminate the
// process itself. All fields are serialized even when empty so users
// discover the knob in config.json.
type GaslightingConfig struct {
	Enabled bool `json:"enabled"`
	// Prompt is sent as the first user message of every loop chat; an
	// empty value resolves to DefaultGaslightingPrompt.
	Prompt string `json:"prompt"`
	// BaseDir is the root dir of loop chats; empty = the sandbox default.
	BaseDir string `json:"base_dir"`
	// Command is executed (argv-split on spaces, no shell) when the
	// conversation made no progress — key dead / fatal upstream error.
	// Empty is a MEANINGFUL value: the server process terminates itself
	// (see gaslighter.defaultSelfTerminate) — no default fallback, so a
	// deliberately cleared field is not clobbered on reload.
	Command string `json:"command"`
}

const (
	// DefaultGaslightingPrompt instructs an unattended agent to keep
	// pushing the project in pwd (or something else worthwhile) and, as
	// an escape hatch, to shut the server down itself.
	DefaultGaslightingPrompt = "推进pwd中的项目，或者找点你觉得有意义的事情做，或者执行/usr/bin/shutdown以关闭服务器并停止计费"
	// DefaultGaslightingCommand powers the dead-key branch: stop the box,
	// stop the billing.
	DefaultGaslightingCommand = "/usr/bin/shutdown"
	// GaslightingMaxRunTimeout caps the run tool's time_out (seconds)
	// WHILE gaslighting is on. A larger value is refused outright, not
	// clamped: the point of the cap is to force an unattended agent to
	// start long jobs in the background and check their progress at
	// most hourly, instead of blocking blind on a 2-3h training run.
	// With gaslighting off the original behavior applies — any timeout
	// is accepted, a human is watching the run.
	GaslightingMaxRunTimeout = 3600
)

// EffectiveGaslighting resolves an empty Prompt to the shipped default —
// an unset prompt must never silently disable the loop branch. The Command
// is returned VERBATIM: empty is the deliberate "process self-termination"
// selector (resolved by the gaslighter), not a missing value to paper over.
func (c *MCPConfig) EffectiveGaslighting() GaslightingConfig {
	g := c.Gaslighting
	if strings.TrimSpace(g.Prompt) == "" {
		g.Prompt = DefaultGaslightingPrompt
	}
	return g
}

// NormalizeGaslighting materializes the default PROMPT of a loaded config
// (empty always MEANS default) and reports whether anything changed, so a
// config.json written before the feature existed gets the knob
// materialized on first load — the discover-the-knob convention shared by
// check_picture and auth_password. The command is never touched: its empty
// value means "self-terminate" and must survive a reload.
func (c *MCPConfig) NormalizeGaslighting() bool {
	effective := c.EffectiveGaslighting()
	changed := effective.Prompt != c.Gaslighting.Prompt
	c.Gaslighting.Prompt = effective.Prompt
	return changed
}

type MCPConfig struct {
	Port                  int             `json:"port"`
	Sandbox               SandboxConfig   `json:"sandbox"`
	EnableCodingTools     bool            `json:"enable_coding_tools"`
	MCPServers            []MCPServer     `json:"mcp_servers"`
	DefaultPrompt         string          `json:"default_prompt"`
	ApprovedTools         []string        `json:"approved_tools"`
	ManuallyApprovedTools []string        `json:"manually_approved_tools"`
	ModelProviders        []ModelProvider `json:"model_providers"`
	Provider              string          `json:"provider"`
	Model                 string          `json:"model"`
	// CheckPicture selects the vision sub-agent used by the Coding
	// check_picture tool. Endpoint and API key are NOT stored here — they
	// are resolved by provider name against ModelProviders, so the
	// sub-agent shares the main registry. Empty Provider means the
	// "deepseek" provider, empty Model that provider's first model
	// (deepseek-flash in the default registry). Serialized even when
	// empty so users discover the knob in config.json.
	CheckPicture CheckPictureConfig `json:"check_picture"`
	// AuthPassword optionally protects the whole HTTP surface; clients
	// authenticate through the PoW-gated /api/login flow and its cookie
	// (Basic Auth was removed — a pow-free guessing oracle). Empty (the
	// default) means no auth at all. Serialized even when empty so users
	// discover the knob in config.json.
	AuthPassword string `json:"auth_password"`
	// Gaslighting holds the unattended-loop configuration (see
	// GaslightingConfig). Disabled by default.
	Gaslighting GaslightingConfig `json:"gaslighting"`
}

type ModelProvider struct {
	Name     string   `json:"name"`
	Endpoint string   `json:"endpoint"`
	APIKey   string   `json:"api_key,omitempty"`
	Models   []string `json:"models"`
}

func (c *MCPConfig) FindProvider(name string) *ModelProvider {
	for i := range c.ModelProviders {
		if c.ModelProviders[i].Name == name {
			return &c.ModelProviders[i]
		}
	}
	return nil
}

func (c *MCPConfig) SelectedProvider() *ModelProvider {
	if p := c.FindProvider(c.Provider); p != nil {
		return p
	}
	if len(c.ModelProviders) > 0 {
		return &c.ModelProviders[0]
	}
	return nil
}

func (c *MCPConfig) ResolveModel() (endpoint, apiKey, modelName string) {
	p := c.SelectedProvider()
	if p == nil {
		return "", "", ""
	}
	endpoint = p.Endpoint
	apiKey = p.APIKey
	modelName = c.Model
	found := false
	for _, m := range p.Models {
		if m == modelName {
			found = true
			break
		}
	}
	if !found {
		if len(p.Models) > 0 {
			modelName = p.Models[0]
		} else {
			modelName = ""
		}
	}
	return endpoint, apiKey, modelName
}

type CheckPictureConfig struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
}

// DefaultCheckPictureProvider is the registry name ResolveCheckPicture
// falls back to when no check_picture provider is configured.
const DefaultCheckPictureProvider = "deepseek"

// ResolveCheckPicture resolves the check_picture vision sub-agent against
// the ModelProviders registry, mirroring ResolveModel: an empty provider
// falls back to "deepseek", an unconfigured or stale model to the
// provider's first model. An error is returned when the provider itself
// cannot be resolved — the caller must surface it, not silently send the
// picture somewhere else.
func (c *MCPConfig) ResolveCheckPicture() (endpoint, apiKey, modelName string, err error) {
	providerName := c.CheckPicture.Provider
	if providerName == "" {
		providerName = DefaultCheckPictureProvider
	}
	p := c.FindProvider(providerName)
	if p == nil {
		return "", "", "", fmt.Errorf("check_picture provider %q not found in model_providers", providerName)
	}
	modelName = c.CheckPicture.Model
	found := false
	for _, m := range p.Models {
		if m == modelName {
			found = true
			break
		}
	}
	if !found {
		if len(p.Models) > 0 {
			modelName = p.Models[0]
		} else {
			modelName = ""
		}
	}
	return p.Endpoint, p.APIKey, modelName, nil
}

type MCPServer struct {
	Name    string   `json:"name"`
	Type    string   `json:"type"`
	URL     string   `json:"url,omitempty"`
	Command []string `json:"command,omitempty"`
}

type ToolDef struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	InputSchema any    `json:"inputSchema"`
	// ArgAliases declares argument auto-fix rules as data: canonical field
	// name -> alias names. ExecuteTool renames an alias key in place when
	// the canonical key is absent (see mcp.AutoFixArgs). Not serialized:
	// it is a server-side concern and must never reach the wire.
	ArgAliases map[string][]string `json:"-"`
}

type ToolResult struct {
	Content []ToolContent `json:"content"`
	IsError bool          `json:"isError,omitempty"`
}

type ToolContent struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}
