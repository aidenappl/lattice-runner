package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/aidenappl/lattice-runner/client"
	"github.com/aidenappl/lattice-runner/config"
	"github.com/gorilla/websocket"
)

const (
	oldToken = "old-token-0123456789abcdef"
	newToken = "lt_wkr_NEW-rotated-token-9f8e7d6c5b4a"
)

func writeEnv(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestRewriteEnvTokenKeepsOtherLines(t *testing.T) {
	cases := map[string]struct{ in, want string }{
		"setup layout": {
			"ORCHESTRATOR_URL=wss://lattice.example/ws/worker\nWORKER_TOKEN=" + oldToken + "\nWORKER_NAME=vm-1\n",
			"ORCHESTRATOR_URL=wss://lattice.example/ws/worker\nWORKER_TOKEN=" + newToken + "\nWORKER_NAME=vm-1\n",
		},
		"comments, blanks, export, no trailing newline": {
			"# lattice\n\nMONITOR_API_KEY=mk_x=y\n  export WORKER_TOKEN=" + oldToken + "\nWORKER_TOKEN_NOTE=keep\nLAST=1",
			"# lattice\n\nMONITOR_API_KEY=mk_x=y\n  export WORKER_TOKEN=" + newToken + "\nWORKER_TOKEN_NOTE=keep\nLAST=1",
		},
		"no token line": {
			"ORCHESTRATOR_URL=wss://x/ws\n",
			"ORCHESTRATOR_URL=wss://x/ws\nWORKER_TOKEN=" + newToken + "\n",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			p := writeEnv(t, tc.in, 0o644)
			if err := rewriteEnvToken(p, newToken); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(p)
			if string(got) != tc.want {
				t.Errorf("got\n%q\nwant\n%q", got, tc.want)
			}
			st, _ := os.Stat(p)
			if st.Mode().Perm() != 0o600 {
				t.Errorf("mode %v, want 0600", st.Mode().Perm())
			}
			entries, _ := os.ReadDir(filepath.Dir(p))
			if len(entries) != 1 {
				t.Errorf("temp files left behind: %v", entries)
			}
		})
	}
}

func TestRewriteEnvTokenFailureLeavesFileUntouched(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	in := "WORKER_TOKEN=" + oldToken + "\n"
	p := writeEnv(t, in, 0o600)
	dir := filepath.Dir(p)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := rewriteEnvToken(p, newToken); err == nil {
		t.Fatal("want an error writing into a read-only directory")
	}
	if got, _ := os.ReadFile(p); string(got) != in {
		t.Errorf("file changed: %q", got)
	}
	if err := rewriteEnvToken(filepath.Join(t.TempDir(), "missing", ".env"), newToken); err == nil {
		t.Fatal("want an error for a missing env file")
	}
}

func TestValidateWorkerToken(t *testing.T) {
	bad := map[string]string{
		"empty":      "",
		"newline":    "abc\ndef",
		"cr":         "abc\rdef",
		"nul":        "abc\x00def",
		"space":      "abc def",
		"quote":      `abc"def`,
		"backslash":  `abc\def`,
		"non-ascii":  "abcé",
		"512 bytes":  strings.Repeat("a", 512),
		"1000 bytes": strings.Repeat("a", 1000),
	}
	for name, tok := range bad {
		err := validateWorkerToken(tok)
		if err == nil {
			t.Errorf("%s: accepted", name)
		} else if tok != "" && strings.Contains(err.Error(), tok) {
			t.Errorf("%s: error echoes the token", name)
		}
	}
	for _, ok := range []string{newToken, strings.Repeat("a", 511), "abc-_.~+/=:"} {
		if err := validateWorkerToken(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
}

// fakeOrchestrator records the token of every handshake and sends first, once, on the
// first connection. Replies arrive on replies.
type fakeOrchestrator struct {
	mu      sync.Mutex
	tokens  []string
	dialed  chan string
	replies chan []byte
}

func newFakeOrchestrator(t *testing.T, first string) (*fakeOrchestrator, string) {
	t.Helper()
	f := &fakeOrchestrator{dialed: make(chan string, 8), replies: make(chan []byte, 16)}
	up := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tok := r.URL.Query().Get("token")
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		f.mu.Lock()
		f.tokens = append(f.tokens, tok)
		n := len(f.tokens)
		f.mu.Unlock()
		f.dialed <- tok
		if n == 1 {
			_ = conn.WriteMessage(websocket.TextMessage, []byte(first))
		}
		for {
			_, b, err := conn.ReadMessage()
			if err != nil {
				return
			}
			f.replies <- b
		}
	}))
	t.Cleanup(srv.Close)
	return f, "ws" + strings.TrimPrefix(srv.URL, "http")
}

func (f *fakeOrchestrator) handshakes() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.tokens)
}

// runRunner connects a WSClient that dispatches token_rotate like main.go does.
func runRunner(t *testing.T, url string, cfg *config.Config) *client.WSClient {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	ws := client.NewWSClient(url, cfg.WorkerToken, 20*time.Millisecond)
	ws.OnMessage(func(env client.Envelope) {
		if env.Type == "token_rotate" {
			handleTokenRotate(dispatchContext(ctx, env), ws, env, cfg)
		}
	})
	done := make(chan struct{})
	go func() { defer close(done); ws.Connect(ctx) }()
	t.Cleanup(func() {
		cancel()
		ws.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Connect did not return")
		}
	})
	return ws
}

func nextReply(t *testing.T, f *fakeOrchestrator) (client.OutgoingMessage, []byte) {
	t.Helper()
	select {
	case b := <-f.replies:
		var m client.OutgoingMessage
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		return m, b
	case <-time.After(5 * time.Second):
		t.Fatal("no reply")
	}
	return client.OutgoingMessage{}, nil
}

// logsMention reports whether any captured record mentions s, in its message or any attr.
func logsMention(h *captureHandler, s string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, r := range h.records {
		line := r.Message + " " + fmt.Sprint(attrs(r))
		if strings.Contains(line, s) {
			return true
		}
	}
	return false
}

func rotateMsg(token string) string {
	b, _ := json.Marshal(map[string]any{"type": "token_rotate", "command_id": "c-1", "request_id": "req-42",
		"payload": map[string]any{"request_id": "req-42", "token": token}})
	return string(b)
}

func TestTokenRotateReconnectsWithTheNewToken(t *testing.T) {
	h := capture(t)
	envPath := writeEnv(t, "ORCHESTRATOR_URL=wss://x/ws\nWORKER_TOKEN="+oldToken+"\nWORKER_NAME=vm-1\n", 0o600)
	cfg := &config.Config{WorkerToken: oldToken, EnvFile: envPath}
	f, url := newFakeOrchestrator(t, rotateMsg(newToken))
	ws := runRunner(t, url, cfg)

	if tok := <-f.dialed; tok != oldToken {
		t.Fatalf("first handshake used %q", tok)
	}
	reply, raw := nextReply(t, f)
	if reply.Type != "token_rotated" || reply.RequestID != "req-42" || reply.Payload["ok"] != true ||
		reply.Payload["request_id"] != "req-42" || reply.Payload["error"] != nil {
		t.Fatalf("reply %s", raw)
	}
	select {
	case tok := <-f.dialed:
		if tok != newToken {
			t.Fatalf("reconnect used the old token")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no reconnect after token_rotated")
	}
	if cfg.WorkerToken != newToken || ws.Token() != newToken {
		t.Error("in-memory token not switched")
	}
	if got, _ := os.ReadFile(envPath); string(got) != "ORCHESTRATOR_URL=wss://x/ws\nWORKER_TOKEN="+newToken+"\nWORKER_NAME=vm-1\n" {
		t.Errorf("env file %q", got)
	}
	if strings.Contains(string(raw), newToken) {
		t.Error("reply echoes the token")
	}
	if !logsMention(h, "token.rotated") {
		t.Error("rotation not logged")
	}
	if logsMention(h, newToken) || logsMention(h, oldToken) {
		t.Error("a token was logged")
	}
}

func TestTokenRotateFailureKeepsTheOldToken(t *testing.T) {
	cases := map[string]struct {
		token string
		env   func(t *testing.T) string
	}{
		"invalid token": {"bad\ntoken-" + newToken, func(t *testing.T) string {
			return writeEnv(t, "WORKER_TOKEN="+oldToken+"\n", 0o600)
		}},
		"unwritable env file": {newToken, func(t *testing.T) string {
			return filepath.Join(t.TempDir(), "missing", ".env")
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			h := capture(t)
			envPath := tc.env(t)
			before, _ := os.ReadFile(envPath)
			cfg := &config.Config{WorkerToken: oldToken, EnvFile: envPath}
			f, url := newFakeOrchestrator(t, rotateMsg(tc.token))
			ws := runRunner(t, url, cfg)
			<-f.dialed

			reply, raw := nextReply(t, f)
			if reply.Type != "token_rotated" || reply.Payload["ok"] != false || reply.Payload["request_id"] != "req-42" {
				t.Fatalf("reply %s", raw)
			}
			if e, _ := reply.Payload["error"].(string); e == "" {
				t.Errorf("no error in %s", raw)
			}
			select {
			case <-f.dialed:
				t.Fatal("reconnected after a failed rotation")
			case <-time.After(200 * time.Millisecond):
			}
			if cfg.WorkerToken != oldToken || ws.Token() != oldToken {
				t.Error("token switched after a failure")
			}
			if after, _ := os.ReadFile(envPath); string(after) != string(before) {
				t.Errorf("env file changed: %q", after)
			}
			if strings.Contains(string(raw), "token-"+newToken) || strings.Contains(string(raw), newToken) {
				t.Error("reply echoes the token")
			}
			if !logsMention(h, "token.rotate_failed") {
				t.Error("failure not logged")
			}
			if logsMention(h, newToken) || logsMention(h, oldToken) {
				t.Error("a token was logged")
			}
		})
	}
}

func TestRegistrationAdvertisesTokenRotate(t *testing.T) {
	if !slices.Contains(CAPABILITIES, "token_rotate") {
		t.Fatalf("CAPABILITIES = %v", CAPABILITIES)
	}
}
