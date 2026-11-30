package coding

import (
	"context"
	"fmt"
	"log"

	"hschat/internal/builtin/sandbox"
	"hschat/internal/model"
)

func (p *Provider) Tools() []model.ToolDef {
	var tools []model.ToolDef

	for name, tool := range p.shellTools {
		desc := tool.Description
		if p.rawShell != nil && p.rawShell.Enabled {
			desc += " (" + p.rawShellName() + ")"
		}
		tools = append(tools, model.ToolDef{
			Name:        name,
			Description: desc,
			InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			},
		})
	}

	if p.rawShell != nil && p.rawShell.Enabled {
		tools = append(tools, model.ToolDef{
			Name:        "run",
			Description: "Run a shell command (" + p.rawShellName() + ")",
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{
						"type":        "string",
						"description": "The command to execute",
					},
					"time_out": map[string]any{
						"type":        "integer",
						"default":     300,
						"description": "Command timeout in seconds. In gaslighting (unattended) mode at most 3600; a larger value is rejected — start long jobs in the background and poll their progress instead.",
					},
					"output_size_limit": map[string]any{
						"type":        "integer",
						"default":     defaultRunOutputSizeLimit,
						"description": "Max chars to keep from output. Truncates output but won't kill the process on hit.",
					},
				},
				"required": []string{"command"},
			},
		})
	}

	return tools
}

func (p *Provider) CallTool(ctx context.Context, name string, args map[string]any) (*model.ToolResult, error) {
	var result string

	rootDir := p.getRootDir()
	if dir, ok := sandbox.RootDirFromContext(ctx); ok {
		rootDir = sandbox.ResolveLiveRootDir(dir, rootDir)
	}

	if name == "run" && p.rawShell != nil && p.rawShell.Enabled {
		cmd, _ := args["command"].(string)
		if cmd == "" {
			cmd = "echo 'no command provided'"
		}
		timeout := 300
		if v, ok := args["time_out"].(float64); ok {
			timeout = int(v)
		}
		// Clamp non-positive values to the default: an explicit 0 (or a
		// negative number hallucinated by the model) would make
		// context.WithTimeout expire instantly and kill the command
		// before it can produce any output.
		if timeout <= 0 {
			timeout = 300
		}
		// The gaslighting timeout gate. Original behavior (gaslighting
		// off): any time_out is accepted — a human is watching and may
		// well want a multi-hour run. Unattended mode REFUSES anything
		// above the ceiling instead of clamping it: an agent asked to
		// "keep working overnight" will happily launch a 2-3h training
		// run and then sit blind on it; the cap forces it to start long
		// jobs in the background and come back to check their progress
		// at most hourly. The error text says exactly that so the model
		// can adapt instead of retrying the same call.
		if timeout > model.GaslightingMaxRunTimeout && p.gaslightingOn() {
			log.Printf("[coding] run timeout refused requested=%d max=%d\n", timeout, model.GaslightingMaxRunTimeout)
			result = fmt.Sprintf("Error: timeout shall not exceed %d seconds while gaslighting (unattended mode) is enabled; the command was not executed. For long-running jobs (training etc.), start them in the background and poll their progress instead of blocking.", model.GaslightingMaxRunTimeout)
			return &model.ToolResult{
				Content: []model.ToolContent{
					{Type: "text", Text: result},
				},
			}, nil
		}
		outputSizeLimit := defaultRunOutputSizeLimit
		if v, ok := args["output_size_limit"].(float64); ok {
			outputSizeLimit = int(v)
		}
		tool := model.ShellTool{
			Command: cmd,
			Timeout: timeout,
		}
		result = p.runShellToolWithLimit(ctx, tool, rootDir, outputSizeLimit)
	} else if tool, ok := p.shellTools[name]; ok {
		result = p.runShellTool(ctx, tool, rootDir)
	} else {
		result = "Error: Unknown tool"
	}

	return &model.ToolResult{
		Content: []model.ToolContent{
			{Type: "text", Text: result},
		},
	}, nil
}
