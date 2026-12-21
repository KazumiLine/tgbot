package tools

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"tgagent/internal/core"
)

// Minimal MCP client: stdio (subprocess JSON-RPC) and streamable HTTP.
type mcpServer struct {
	ID, Name, Transport, Command, Args, URL string
}

type mcpClient struct {
	srv    mcpServer
	mu     sync.Mutex
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	reader *bufio.Reader
	nextID int
	tools  []mcpToolDef
}

type mcpToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

var (
	mcpMu      sync.Mutex
	mcpClients = map[string]*mcpClient{}
)

func loadMCPServers(d *Deps, accountID string) []mcpServer {
	if d.Store == nil {
		return nil
	}
	rows, err := d.Store.DB().Query(`SELECT id,name,transport,command,args,url FROM mcp_servers
		WHERE account_id=? AND enabled=1 ORDER BY id`, accountID)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []mcpServer
	for rows.Next() {
		var s mcpServer
		if rows.Scan(&s.ID, &s.Name, &s.Transport, &s.Command, &s.Args, &s.URL) == nil {
			out = append(out, s)
		}
	}
	return out
}

func getMCPClient(srv mcpServer) (*mcpClient, error) {
	mcpMu.Lock()
	defer mcpMu.Unlock()
	if c, ok := mcpClients[srv.ID]; ok {
		return c, nil
	}
	c := &mcpClient{srv: srv}
	if err := c.connect(); err != nil {
		return nil, err
	}
	mcpClients[srv.ID] = c
	return c, nil
}

func (c *mcpClient) connect() error {
	if c.srv.Transport == "http" {
		// stateless-ish: initialize + list via POST
		if _, err := c.rpcHTTP("initialize", map[string]any{
			"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "tgagent", "version": "1.0"},
		}); err != nil {
			return err
		}
	} else {
		args := strings.Fields(c.srv.Args)
		cmd := exec.Command(c.srv.Command, args...)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			return err
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			return err
		}
		if err := cmd.Start(); err != nil {
			return err
		}
		c.cmd, c.stdin, c.reader = cmd, stdin, bufio.NewReader(stdout)
		if _, err := c.rpcStdio("initialize", map[string]any{
			"protocolVersion": "2025-03-26", "capabilities": map[string]any{},
			"clientInfo": map[string]any{"name": "tgagent", "version": "1.0"},
		}); err != nil {
			return err
		}
		_ = c.notifyStdio("notifications/initialized", map[string]any{})
	}
	res, err := c.call("tools/list", map[string]any{})
	if err != nil {
		return err
	}
	var parsed struct {
		Tools []mcpToolDef `json:"tools"`
	}
	if err := json.Unmarshal(res, &parsed); err != nil {
		return err
	}
	c.tools = parsed.Tools
	return nil
}

func (c *mcpClient) call(method string, params any) (json.RawMessage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.srv.Transport == "http" {
		return c.rpcHTTP(method, params)
	}
	return c.rpcStdio(method, params)
}

func (c *mcpClient) rpcStdio(method string, params any) (json.RawMessage, error) {
	c.nextID++
	id := c.nextID
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if _, err := c.stdin.Write(append(req, '\n')); err != nil {
		return nil, err
	}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		line, err := c.reader.ReadBytes('\n')
		if err != nil {
			return nil, err
		}
		var resp struct {
			ID     int             `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(line, &resp) != nil || resp.ID != id {
			continue
		}
		if resp.Error != nil {
			return nil, fmt.Errorf("mcp %s: %s", method, resp.Error.Message)
		}
		return resp.Result, nil
	}
	return nil, fmt.Errorf("mcp %s timeout", method)
}

func (c *mcpClient) notifyStdio(method string, params any) error {
	req, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
	_, err := c.stdin.Write(append(req, '\n'))
	return err
}

func (c *mcpClient) rpcHTTP(method string, params any) (json.RawMessage, error) {
	c.nextID++
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.nextID, "method": method, "params": params})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "POST", c.srv.URL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	// SSE framing: take last data: line
	text := string(raw)
	if strings.Contains(text, "data:") {
		lines := strings.Split(text, "\n")
		for i := len(lines) - 1; i >= 0; i-- {
			if strings.HasPrefix(lines[i], "data:") {
				text = strings.TrimSpace(strings.TrimPrefix(lines[i], "data:"))
				break
			}
		}
	}
	var parsed struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(text), &parsed); err != nil {
		return nil, fmt.Errorf("mcp http parse: %w", err)
	}
	if parsed.Error != nil {
		return nil, fmt.Errorf("mcp %s: %s", method, parsed.Error.Message)
	}
	return parsed.Result, nil
}

func (c *mcpClient) callTool(name string, args json.RawMessage) (string, error) {
	var argMap any
	_ = json.Unmarshal(args, &argMap)
	res, err := c.call("tools/call", map[string]any{"name": name, "arguments": argMap})
	if err != nil {
		return "", err
	}
	var parsed struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(res, &parsed) == nil && len(parsed.Content) > 0 {
		var parts []string
		for _, p := range parsed.Content {
			if p.Text != "" {
				parts = append(parts, p.Text)
			}
		}
		if parsed.IsError {
			return strings.Join(parts, "\n"), fmt.Errorf("mcp tool error")
		}
		return strings.Join(parts, "\n"), nil
	}
	return string(res), nil
}

// mcpSpecs builds tool specs from configured MCP servers (best
// effort). MCP tools are never ReadOnly (unknown side effects), so
// read-only runs and non-full-access chats do not get them; they
// take part in catalog narrowing / search_tools / call_tool like
// builtins.
func mcpSpecs(d *Deps, tc core.ToolContext) []Spec {
	if tc.ReadOnly || (!tc.FullAccess && tc.Initiator != "operator" && tc.Initiator != "routine") {
		return nil
	}
	var out []Spec
	for _, srv := range loadMCPServers(d, tc.AccountID) {
		client, err := getMCPClient(srv)
		if err != nil {
			if d.Store != nil {
				d.Store.Log("warn", fmt.Sprintf("mcp %s connect failed: %v", srv.Name, err))
			}
			continue
		}
		for _, td := range client.tools {
			spec := Spec{
				Name:     "mcp_" + sanitize(srv.Name) + "_" + sanitize(td.Name),
				Desc:     td.Description,
				Category: CatMCP,
				Schema:   string(td.InputSchema),
				Run: func(ctx context.Context, d *Deps, tc core.ToolContext, args json.RawMessage) (string, error) {
					return client.callTool(td.Name, args)
				},
			}
			out = append(out, spec)
		}
	}
	return out
}

func sanitize(s string) string {
	r := strings.NewReplacer("-", "_", ".", "_", " ", "_", "/", "_")
	return r.Replace(s)
}
