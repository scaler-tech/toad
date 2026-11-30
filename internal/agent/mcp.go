package agent

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"github.com/scaler-tech/toad/internal/config"
)

var varPattern = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// ExpandVars replaces ${NAME} references in s using getenv and returns the
// names that were unset or empty (deduplicated, in first-seen order). Values
// are never included in the missing list.
func ExpandVars(s string, getenv func(string) string) (string, []string) {
	var missing []string
	seen := map[string]bool{}
	out := varPattern.ReplaceAllStringFunc(s, func(m string) string {
		name := varPattern.FindStringSubmatch(m)[1]
		v := getenv(name)
		if v == "" {
			if !seen[name] {
				seen[name] = true
				missing = append(missing, name)
			}
			return m
		}
		return v
	})
	return out, missing
}

// RenderedServer is the exact per-server entry written into the Claude CLI's
// --mcp-config file. Only the fields relevant to the server's transport are
// populated; the rest are omitted via omitempty.
type RenderedServer struct {
	Type    string            `json:"type,omitempty"`
	URL     string            `json:"url,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Command string            `json:"command,omitempty"`
	Args    []string          `json:"args,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// mcpConfigJSON is the top-level document shape expected by `claude --mcp-config`.
type mcpConfigJSON struct {
	MCPServers map[string]RenderedServer `json:"mcpServers"`
}

// expandMap expands ${VAR} in every value, accumulating missing var names.
func expandMap(in map[string]string, getenv func(string) string, missing *[]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		ev, m := ExpandVars(v, getenv)
		out[k] = ev
		*missing = append(*missing, m...)
	}
	return out
}

// RenderMCPServers expands ${VAR} references in env and header values.
// Servers referencing unset variables are left out of rendered and reported
// in invalid (server -> sorted, deduplicated variable names). Args are passed
// literally. An AuthTokenEnv that is unset just omits the Authorization
// header (existing behavior).
func RenderMCPServers(servers map[string]config.MCPServerConfig, getenv func(string) string) (rendered map[string]RenderedServer, invalid map[string][]string) {
	rendered = make(map[string]RenderedServer, len(servers))
	invalid = map[string][]string{}
	for name, s := range servers {
		var missing []string
		var entry RenderedServer
		if s.Command != "" {
			entry = RenderedServer{
				Command: s.Command,
				Args:    s.Args,
				Env:     expandMap(s.Env, getenv, &missing),
			}
		} else {
			entry = RenderedServer{Type: "http", URL: s.URL, Headers: expandMap(s.Headers, getenv, &missing)}
			if s.AuthTokenEnv != "" {
				if token := getenv(s.AuthTokenEnv); token != "" {
					if entry.Headers == nil {
						entry.Headers = map[string]string{}
					}
					entry.Headers["Authorization"] = "Bearer " + token
				}
			}
		}
		if len(missing) > 0 {
			seen := map[string]bool{}
			var uniq []string
			for _, m := range missing {
				if !seen[m] {
					seen[m] = true
					uniq = append(uniq, m)
				}
			}
			sort.Strings(uniq)
			invalid[name] = uniq
			continue
		}
		rendered[name] = entry
	}
	return rendered, invalid
}

// WriteMCPConfig renders servers (expanding ${VAR} from the environment) into
// an MCP config JSON file compatible with the Claude CLI's --mcp-config flag
// and writes it (mode 0600) inside dir. It returns the path, the rendered
// servers and the invalid ones (server -> missing variable names). When
// servers is empty, or no server could be rendered, path is "" and no file is
// written.
func WriteMCPConfig(dir string, servers map[string]config.MCPServerConfig) (path string, rendered map[string]RenderedServer, invalid map[string][]string, err error) {
	if len(servers) == 0 {
		return "", nil, nil, nil
	}
	rendered, invalid = RenderMCPServers(servers, os.Getenv)
	if len(rendered) == 0 {
		return "", rendered, invalid, nil
	}

	data, err := json.MarshalIndent(mcpConfigJSON{MCPServers: rendered}, "", "  ")
	if err != nil {
		return "", rendered, invalid, fmt.Errorf("marshal mcp config: %w", err)
	}

	path = filepath.Join(dir, "mcp-config.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", rendered, invalid, fmt.Errorf("write mcp config: %w", err)
	}
	return path, rendered, invalid, nil
}

// AllowedMCPToolNames returns the --allowedTools entries for servers:
// "mcp__<server>__<tool>" per allowed tool, or "mcp__<server>__*" when the
// server has no AllowedTools. Servers named in skip are omitted. Sorted.
func AllowedMCPToolNames(servers map[string]config.MCPServerConfig, skip map[string][]string) []string {
	var out []string
	for name, s := range servers {
		if _, bad := skip[name]; bad {
			continue
		}
		if len(s.AllowedTools) == 0 {
			out = append(out, "mcp__"+name+"__*")
			continue
		}
		for _, t := range s.AllowedTools {
			out = append(out, "mcp__"+name+"__"+t)
		}
	}
	sort.Strings(out)
	return out
}
