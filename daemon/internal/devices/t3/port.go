package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"time"
)

// Port reaches the T3 server's MCP. Direct talks to it over HTTP; Hop runs
// Direct inside the VM through `sbx exec`.
type Port interface {
	// ListTools returns T3's tools/list definitions as T3 wrote them.
	ListTools(ctx context.Context) ([]json.RawMessage, error)
	// CallTool returns T3's tools/call result. A JSON-RPC error from T3 is a
	// *RPCError: T3 answered and refused.
	CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error)
}

// RPCError is a JSON-RPC error T3 answered with.
type RPCError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("T3 refused the call (%d): %s", e.Code, e.Message)
}

// JSON-RPC's invalid params code: T3 rejected the arguments.
const rpcInvalidParams = -32602

// Request is one t3-call request, read from stdin.
type Request struct {
	Method    string          `json:"method"`
	Name      string          `json:"name,omitempty"`
	Arguments json.RawMessage `json:"arguments,omitempty"`
}

// Response is the t3-call answer, written to stdout: the tools, the call's
// result, or T3's JSON-RPC error.
type Response struct {
	Tools  []json.RawMessage `json:"tools,omitempty"`
	Result json.RawMessage   `json:"result,omitempty"`
	Error  *RPCError         `json:"error,omitempty"`
}

// The t3-call methods.
const (
	MethodListTools = "tools/list"
	MethodCallTool  = "tools/call"
)

// Serve answers one Request from in with port and writes the Response to out.
// It returns an error, and writes nothing, when T3 gave no answer.
func Serve(ctx context.Context, port Port, in io.Reader, out io.Writer) error {
	var req Request
	if err := json.NewDecoder(in).Decode(&req); err != nil {
		return fmt.Errorf("t3-call: read the request: %w", err)
	}
	var resp Response
	switch req.Method {
	case MethodListTools:
		tools, err := port.ListTools(ctx)
		if err != nil {
			return err
		}
		resp.Tools = tools
	case MethodCallTool:
		args := req.Arguments
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		result, err := port.CallTool(ctx, req.Name, args)
		var rpc *RPCError
		switch {
		case errors.As(err, &rpc):
			resp.Error = rpc
		case err != nil:
			return err
		default:
			resp.Result = result
		}
	default:
		return fmt.Errorf("t3-call: unknown method %q", req.Method)
	}
	return json.NewEncoder(out).Encode(resp)
}

// Runner runs one command with stdin and returns its stdout. A fake replaces
// it in tests.
type Runner func(ctx context.Context, bin string, args []string, stdin []byte) (stdout []byte, err error)

// ExecRunner runs the command on this computer.
func ExecRunner(ctx context.Context, bin string, args []string, stdin []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	// A child of sbx that keeps the pipes open must not hold the call past
	// its deadline.
	cmd.WaitDelay = 2 * time.Second
	cmd.Stdin = bytes.NewReader(stdin)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("%s: %w", bin, ctx.Err())
		}
		return nil, fmt.Errorf("%s: %v: %s", bin, err, tail(stderr.String(), 400))
	}
	return stdout.Bytes(), nil
}

// Hop reaches T3 inside a sandbox VM: `sbx exec -i <VM> <relayd> t3-call`,
// with the Request on stdin. The VM's relayd holds the T3 session; nothing on
// this side does.
type Hop struct {
	// VM is the sbx VM name.
	VM string
	// Relayd is relayd's absolute path inside the VM.
	Relayd string
	// Run runs sbx; nil means ExecRunner.
	Run Runner
}

func (h Hop) call(ctx context.Context, req Request) (Response, error) {
	stdin, err := json.Marshal(req)
	if err != nil {
		return Response{}, err
	}
	run := h.Run
	if run == nil {
		run = ExecRunner
	}
	stdout, err := run(ctx, "sbx", []string{"exec", "-i", h.VM, h.Relayd, "t3-call"}, stdin)
	if err != nil {
		return Response{}, err
	}
	// sbx may print around the answer; the answer is one JSON object.
	start, end := bytes.IndexByte(stdout, '{'), bytes.LastIndexByte(stdout, '}')
	if start < 0 || end < start {
		return Response{}, fmt.Errorf("t3-call printed no answer: %s", tail(string(stdout), 200))
	}
	var resp Response
	if err := json.Unmarshal(stdout[start:end+1], &resp); err != nil {
		return Response{}, fmt.Errorf("t3-call printed an unreadable answer: %w", err)
	}
	return resp, nil
}

// ListTools implements Port.
func (h Hop) ListTools(ctx context.Context) ([]json.RawMessage, error) {
	resp, err := h.call(ctx, Request{Method: MethodListTools})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	return resp.Tools, nil
}

// CallTool implements Port.
func (h Hop) CallTool(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	resp, err := h.call(ctx, Request{Method: MethodCallTool, Name: name, Arguments: args})
	if err != nil {
		return nil, err
	}
	if resp.Error != nil {
		return nil, resp.Error
	}
	if len(resp.Result) == 0 {
		return nil, errors.New("t3-call answered without a result")
	}
	return resp.Result, nil
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}
