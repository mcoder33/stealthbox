package stealthbox

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// macSessionBridge serves the Mac bridge for a Codex fixture whose project is
// the Mac local_root, and returns the VM-side configuration that reaches it.
func macSessionBridge(t *testing.T, allowSessions bool) (Config, string) {
	t.Helper()
	fixture, _, rollout := codexSessionFixture(t, "answer")
	mac := bridgeConfig(t)
	mac.Agents = fixture.Agents
	mac.Workspace.LocalRoot = fixture.Workspace.VMRoot
	mac.Workspace.VMRoot = t.TempDir() // VM paths never widen the Mac scope.
	mac.Bridge.AllowSessions = allowSessions
	dir, err := os.MkdirTemp("/tmp", "sb-mac-session-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	mac.Bridge.Socket = filepath.Join(dir, "bridge.sock")
	listener, err := net.Listen("unix", mac.Bridge.Socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: BridgeHandler(mac)}
	t.Cleanup(func() { _ = server.Close() })
	go func() { _ = server.Serve(listener) }()

	vm := mac
	vm.Bridge.AllowSessions = true
	vm.Workspace.VMRoot = "/checkout"
	return vm, rollout
}

func callMacSessionMCP(t *testing.T, c Config, name string, args map[string]any) (tools string, isError bool, text string) {
	t.Helper()
	t.Setenv("STEALTHBOX_SCOPE", "workspace")
	params, err := json.Marshal(map[string]any{"name": name, "arguments": args})
	if err != nil {
		t.Fatal(err)
	}
	in := "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/list\"}\n" +
		"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":" + string(params) + "}\n"
	var out bytes.Buffer
	if err := ServeMCP(context.Background(), c, strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	responses := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(responses) != 2 {
		t.Fatal(out.String())
	}
	var response struct {
		Result struct {
			IsError bool
			Content []struct{ Text string }
		}
	}
	if err := json.Unmarshal([]byte(responses[1]), &response); err != nil || len(response.Result.Content) != 1 {
		t.Fatal(responses[1])
	}
	return responses[0], response.Result.IsError, response.Result.Content[0].Text
}

func TestMCPMacSessionAskReachesMacCodexAsMarkedAgentMessage(t *testing.T) {
	c, rollout := macSessionBridge(t, true)
	message := "Проверь границы.\n"
	tools, isError, text := callMacSessionMCP(t, c, "mac_session_ask", map[string]any{"target": "codex:" + codexTestID, "message": message})
	if !strings.Contains(tools, `"name":"mac_session_ask"`) || !strings.Contains(tools, `"name":"mac_session_list"`) {
		t.Fatal(tools)
	}
	var reply sessionReply
	if isError || json.Unmarshal([]byte(text), &reply) != nil {
		t.Fatalf("isError = %t, text = %s", isError, text)
	}
	if want := (sessionReply{Agent: "codex", ID: codexTestID, Answer: "correlated answer"}); reply != want {
		t.Fatalf("reply = %#v, want %#v", reply, want)
	}
	queued, err := os.ReadFile(rollout + ".queued")
	if err != nil || string(queued) != macAgentMessageMarker+message {
		t.Fatalf("queued = %q, err = %v", queued, err)
	}
}

func TestMacSessionAskAllowsEscapedMessageAtTextLimit(t *testing.T) {
	c, rollout := macSessionBridge(t, true)
	const firstLine = "Первая строка `<example>` \"пример\" 🌊\r\n"
	// A control byte needs six JSON bytes. The decoded text is exactly 1 MiB.
	message := firstLine + strings.Repeat("\x1a", macSessionMaxMessage-len(firstLine))
	args, err := json.Marshal(macSessionRequest{Target: "codex:" + codexTestID, Message: message})
	if err != nil {
		t.Fatal(err)
	}
	answer, err := callMacSessionTool(t.Context(), c, macSessionAskTool, args)
	if err != nil {
		t.Fatal(err)
	}
	var reply sessionReply
	if err := json.Unmarshal([]byte(answer), &reply); err != nil {
		t.Fatal(err)
	}
	if want := (sessionReply{Agent: "codex", ID: codexTestID, Answer: "correlated answer"}); reply != want {
		t.Fatalf("reply = %#v, want %#v", reply, want)
	}
	queued, err := os.ReadFile(rollout + ".queued")
	if err != nil {
		t.Fatal(err)
	}
	if string(queued) != macAgentMessageMarker+message {
		t.Fatalf("queued text differs from original, length = %d", len(queued))
	}
}

func TestMCPMacSessionListUsesTheMacLocalRoot(t *testing.T) {
	c, _ := macSessionBridge(t, true)
	_, isError, text := callMacSessionMCP(t, c, "mac_session_list", map[string]any{})
	var list macSessionList
	if isError || json.Unmarshal([]byte(text), &list) != nil {
		t.Fatalf("isError = %t, text = %s", isError, text)
	}
	if len(list.Sessions) != 1 || list.Sessions[0].ID != codexTestID || list.Sessions[0].Agent != "codex" {
		t.Fatalf("sessions = %#v", list.Sessions)
	}
}

func TestMacSessionDialogueNeedsTheMacSwitch(t *testing.T) {
	c, rollout := macSessionBridge(t, false)
	_, isError, text := callMacSessionMCP(t, c, "mac_session_ask", map[string]any{"target": "codex:" + codexTestID, "message": "hello"})
	if !isError || !strings.Contains(text, "allow_sessions") {
		t.Fatalf("isError = %t, text = %s", isError, text)
	}
	if _, err := os.Stat(rollout + ".queued"); !os.IsNotExist(err) {
		t.Fatalf("message was queued despite the disabled switch: %v", err)
	}

	c.Bridge.AllowSessions = false
	tools, isError, _ := callMacSessionMCP(t, c, "mac_session_list", map[string]any{})
	if strings.Contains(tools, "mac_session") || !isError {
		t.Fatalf("disabled VM profile still offers Mac sessions: %s", tools)
	}
}

func TestBridgeMacSessionRejectsMalformedRequests(t *testing.T) {
	c := bridgeConfig(t)
	c.Bridge.AllowSessions = true
	c.Workspace.LocalRoot = t.TempDir()
	h := BridgeHandler(c)
	for _, body := range []string{
		`{"target":"codex:bad id","message":"x"}`,
		`{"target":"codex:` + codexTestID + `","message":"  "}`,
		`{"message":"x"}`,
		`not json`,
	} {
		req := httptest.NewRequest(http.MethodPost, "http://unix"+macSessionEndpoint, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+c.Bridge.Token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: code = %d, body = %s", body, rec.Code, rec.Body.String())
		}
	}
}

func TestBridgeMacSessionRejectsOversizeRequests(t *testing.T) {
	c := bridgeConfig(t)
	c.Bridge.AllowSessions = true
	h := BridgeHandler(c)
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"decoded message", `{"target":"codex:` + codexTestID + `","message":"` +
			strings.Repeat("x", macSessionMaxMessage+1) + `"}`, "at most 1 MiB"},
		{"encoded request", strings.Repeat(" ", 6*macSessionMaxMessage+4096) + `{}`, "invalid Mac session request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://unix"+macSessionEndpoint, strings.NewReader(tc.body))
			req.Header.Set("Authorization", "Bearer "+c.Bridge.Token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.want) {
				t.Fatalf("HTTP %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
