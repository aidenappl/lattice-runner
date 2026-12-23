package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/aidenappl/lattice-runner/client"
	"github.com/aidenappl/lattice-runner/config"
)

// CAPABILITIES are the optional protocol features this runner supports, sent as
// `capabilities` in its registration. lattice-api only sends a command that needs one
// (e.g. token_rotate) to a runner that advertised it.
var CAPABILITIES = []string{"token_rotate"}

// tokenRotateMaxBytes bounds a rotated worker token.
const tokenRotateMaxBytes = 512

// validateWorkerToken checks a token before it is written to the env file. Errors never
// include the token. Besides the protocol's rules (non-empty, no newline, under 512 bytes)
// it refuses anything systemd's EnvironmentFile parsing would change or split: control
// characters, whitespace, quotes and backslashes.
func validateWorkerToken(token string) error {
	if token == "" {
		return errors.New("token is empty")
	}
	if len(token) >= tokenRotateMaxBytes {
		return fmt.Errorf("token is %d bytes, must be under %d", len(token), tokenRotateMaxBytes)
	}
	for _, r := range token {
		switch {
		case r == '\n' || r == '\r':
			return errors.New("token contains a newline")
		case r < 0x20 || r == 0x7f:
			return errors.New("token contains a control character")
		case r == ' ' || r == '"' || r == '\'' || r == '\\':
			return errors.New("token contains whitespace, a quote or a backslash")
		case r > 0x7e:
			return errors.New("token is not printable ASCII")
		}
	}
	return nil
}

// rewriteEnvToken sets WORKER_TOKEN in the env file at path, atomically: it writes a temp
// file in the same directory (mode 0600), fsyncs it, renames it over path and fsyncs the
// directory. Every other line is kept as it was; every WORKER_TOKEN line (with or without
// `export `) gets the new value, and one is appended if there is none. If anything fails
// the file is left untouched.
func rewriteEnvToken(path, token string) error {
	old, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read env file: %w", err)
	}
	lines := strings.Split(string(old), "\n")
	found := false
	for i, line := range lines {
		trimmed := strings.TrimLeft(line, " \t")
		indent := line[:len(line)-len(trimmed)]
		for _, prefix := range []string{"WORKER_TOKEN=", "export WORKER_TOKEN="} {
			if strings.HasPrefix(trimmed, prefix) {
				lines[i] = indent + prefix + token
				found = true
				break
			}
		}
	}
	if !found {
		if n := len(lines); n > 0 && lines[n-1] == "" {
			lines = append(lines[:n-1], "WORKER_TOKEN="+token, "")
		} else {
			lines = append(lines, "WORKER_TOKEN="+token)
		}
	}
	out := strings.Join(lines, "\n")

	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".env.rotate-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.WriteString(out); err != nil {
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("fsync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	committed = true
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

// handleTokenRotate handles token_rotate {request_id, token}: lattice-api replacing this
// worker's token (APL-930). On success the new token is in the env file and in memory, the
// runner replies token_rotated {request_id, ok: true} on the current socket, closes it and
// reconnects with the new token. On any failure it replies ok: false with the error and
// keeps the old token and the connection. The token is never logged or echoed.
func handleTokenRotate(ctx context.Context, ws *client.WSClient, env client.Envelope, cfg *config.Config) {
	requestID := env.RequestID
	if requestID == "" {
		requestID, _ = env.Payload["request_id"].(string)
	}
	token, _ := env.Payload["token"].(string)
	reply := func(err error) client.OutgoingMessage {
		p := map[string]any{"request_id": requestID, "ok": err == nil}
		if err != nil {
			p["error"] = err.Error()
		}
		return client.OutgoingMessage{Type: "token_rotated", RequestID: requestID, Payload: p}
	}

	err := validateWorkerToken(token)
	if err == nil {
		err = rewriteEnvToken(cfg.EnvFile, token)
	}
	if err != nil {
		slog.WarnContext(ctx, "worker token rotation failed, keeping the current token", "component", "runner",
			"event", "token.rotate_failed", "env_file", cfg.EnvFile, "error", err)
		wsSendReliable(ctx, ws, "token_rotated", reply(err))
		return
	}

	cfg.WorkerToken = token
	slog.InfoContext(ctx, "worker token rotated, reconnecting with the new token", "component", "runner",
		"event", "token.rotated", "env_file", cfg.EnvFile)
	if err := ws.ReplyAndReconnect(stampPayload(ctx, reply(nil)), token); err != nil {
		// The new token is persisted and in use from the next dial; lattice-api sees the
		// reconnect even without the reply.
		slog.WarnContext(ctx, "token_rotated reply not sent", "component", "runner", "error", err)
	}
}
