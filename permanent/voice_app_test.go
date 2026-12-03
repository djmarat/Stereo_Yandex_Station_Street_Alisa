package main

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func TestVoiceAppResponseRequiresExactReadiness(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"ready", `{"pid":40,"agent_connected":true,"login_saved":true,"settings":{"label":"synthetic private data"}}`, "ready"},
		{"wrong-pid", `{"pid":41,"agent_connected":true,"login_saved":true}`, "app-not-ready"},
		{"lost-agent", `{"pid":40,"agent_connected":false,"login_saved":true}`, "app-not-ready"},
		{"login-missing", `{"pid":40,"agent_connected":true,"login_saved":false}`, "app-not-ready"},
		{"unknown", `{"pid":40,"agent_connected":true}`, "app-not-ready"},
		{"type-confusion", `{"pid":"40","agent_connected":true,"login_saved":true}`, "app-invalid"},
		{"duplicate-key", `{"pid":40,"agent_connected":false,"agent_connected":true,"login_saved":true}`, "app-invalid"},
		{"null", `{"pid":40,"agent_connected":null,"login_saved":true}`, "app-not-ready"},
		{"trailing", `{"pid":40,"agent_connected":true,"login_saved":true}{}`, "app-invalid"},
		{"malformed", `{"pid":40,"agent_connected":true,"login_saved":true,`, "app-invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := voiceAppVerdict([]byte(tc.body), 40); got != tc.want {
				t.Fatalf("verdict=%s want=%s", got, tc.want)
			}
		})
	}
}

func TestVoiceAppCommandOnlyInvokesTrustedDispatchStatus(t *testing.T) {
	c := voiceAppCommand(context.Background(), "/usr/bin/setpriv", "/trusted/voice/dispatch")
	if c.Path != "/usr/bin/setpriv" || strings.Join(c.Args, "|") != "/usr/bin/setpriv|--no-new-privs|/trusted/voice/dispatch|status" || c.Stdin != nil || c.Stderr != nil {
		t.Fatal("unexpected command contract")
	}
	for _, env := range c.Env {
		if strings.HasPrefix(env, "LD_") {
			t.Fatal("inherited loader environment")
		}
	}
}

func TestVoiceAppExecBoundsOutputAndTime(t *testing.T) {
	if got := runVoiceApp(exec.CommandContext(context.Background(), "/usr/bin/printf", `{"pid":40,"agent_connected":true,"login_saved":true}`), 40); got != "ready" {
		t.Fatalf("valid command output: %s", got)
	}
	if got := runVoiceApp(exec.CommandContext(context.Background(), "/usr/bin/yes", "synthetic"), 40); got != "app-invalid" {
		t.Fatalf("oversized command output: %s", got)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if got := runVoiceApp(exec.CommandContext(ctx, "/bin/sleep", "4"), 40); got != "app-unavailable" || time.Since(start) > time.Second {
		t.Fatalf("unbounded command: %s (%v)", got, time.Since(start))
	}
}

func TestVoiceStatusCLIBypassesStereoSetup(t *testing.T) {
	dir := t.TempDir()
	s := &service{d: p(dir, "absent-package"), r: p(dir, "no-run-dir"), b: p(dir, "no-voice-dir")}
	if err := s.runCLI("voice-status-native"); err == nil || err.Error() != "voice-not-ready" {
		t.Fatalf("unexpected CLI result: %v", err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("diagnostic changed stereo state")
	}
}
