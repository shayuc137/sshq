package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shayuc137/sshq/internal/exec"
	"github.com/shayuc137/sshq/internal/ipc"
	"github.com/shayuc137/sshq/internal/output"
	"github.com/shayuc137/sshq/internal/remote"
	"github.com/spf13/cobra"
)

func TestShellForExec(t *testing.T) {
	profile := &remote.Profile{Shell: remote.PowerShell}
	if got := shellForExec(profile, "bash"); got != "bash" {
		t.Errorf("override shell = %q, want bash", got)
	}
	if got := shellForExec(profile, ""); got != "powershell" {
		t.Errorf("profile shell = %q, want powershell", got)
	}
	if got := shellForExec(nil, ""); got != "" {
		t.Errorf("empty shell = %q, want empty", got)
	}
}

func TestNormalizeRemoteResultDecodesWindowsOutput(t *testing.T) {
	result := &exec.Result{
		ExitCode: 1,
		Stdout:   string([]byte{0xD6, 0xD0, 0xCE, 0xC4}),
		Stderr:   string([]byte{0xB4, 0xED, 0xCE, 0xF3}),
	}
	normalizeRemoteResult(result, &remote.Profile{OS: remote.Windows, Encoding: "gbk"}, "powershell")
	if result.Stdout != "中文" || result.Stderr != "错误" {
		t.Fatalf("normalized result = stdout %q stderr %q", result.Stdout, result.Stderr)
	}
}

func TestAppendPowerShellVariableHint(t *testing.T) {
	tests := []struct {
		name     string
		stderr   string
		shell    string
		exitCode int
		wantHint bool
	}{
		{name: "parser error", stderr: "ParserError: unexpected token\n", shell: "powershell", exitCode: 1, wantHint: true},
		{name: "terminator error via pwsh", stderr: "FullyQualifiedErrorId: TerminatorExpectedAtEndOfString", shell: "pwsh.exe", exitCode: 1, wantHint: true},
		{name: "strict variable error", stderr: "Variable is not set.", shell: "powershell", exitCode: 1, wantHint: true},
		{name: "successful command", stderr: "ParserError appears in user output", shell: "powershell", exitCode: 0},
		{name: "different shell", stderr: "ParserError: unexpected token", shell: "bash", exitCode: 1},
		{name: "unrelated error", stderr: "Access is denied", shell: "powershell", exitCode: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := appendPowerShellVariableHint(tt.stderr, tt.shell, tt.exitCode)
			if hasHint := strings.Contains(got, powerShellVariableHint); hasHint != tt.wantHint {
				t.Fatalf("stderr = %q, hint=%v, want %v", got, hasHint, tt.wantHint)
			}
			if !strings.HasPrefix(got, tt.stderr) {
				t.Fatalf("original stderr changed: got %q, want prefix %q", got, tt.stderr)
			}
		})
	}
}

func TestInvalidateSuspectedStaleProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "profiles.json")
	cache, err := remote.NewCache(time.Hour, remote.WithCachePath(path))
	if err != nil {
		t.Fatal(err)
	}
	profile := &remote.Profile{Shell: remote.Cmd, DetectedAt: time.Now().Unix()}
	cache.Put("example.test", "22", profile)
	result := &exec.Result{ExitCode: 1, Stdout: "#< CLIXML\n<Objs />"}

	if !invalidateSuspectedStaleProfile(cache, "example.test", "22", profile, result) {
		t.Fatal("stale profile was not invalidated")
	}
	if _, ok := cache.Get("example.test", "22"); ok {
		t.Fatal("stale profile remains cached")
	}
	result.Stderr = appendStaleProfileHint(result.Stderr, "win")
	if !strings.Contains(result.Stderr, "sshq doctor win") {
		t.Fatalf("stderr = %q, want recovery hint", result.Stderr)
	}
}

func TestInvalidateSuspectedStaleProfileKeepsOrdinaryExit(t *testing.T) {
	profile := &remote.Profile{Shell: remote.Bash}
	result := &exec.Result{ExitCode: 7, Stderr: "permission denied"}

	if invalidateSuspectedStaleProfile(nil, "example.test", "22", profile, result) {
		t.Fatal("ordinary non-zero exit was treated as a stale profile")
	}
	if result.ExitCode != 7 || result.Stderr != "permission denied" {
		t.Fatalf("result changed: %+v", result)
	}
}

func TestRootShortcutRequiresConfiguredAlias(t *testing.T) {
	cmd, _, _ := rootCommandForTest(t, "web-1")
	cmd.SetArgs([]string{"web-1"})

	err := cmd.Execute()
	var cmdErr *output.CmdError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("expected output.CmdError, got %v", err)
	}
	if !strings.Contains(cmdErr.Hint, "command required") {
		t.Fatalf("hint = %q, want command required", cmdErr.Hint)
	}
}

func TestRootShortcutSupportsExecFlags(t *testing.T) {
	missingScript := filepath.Join(t.TempDir(), "missing.sh")
	tests := []struct {
		name string
		args []string
	}{
		{
			name: "canonical",
			args: []string{"exec", "web-1", "echo ok", "--script-file", missingScript, "--shell", "bash", "--no-daemon"},
		},
		{
			name: "shortcut",
			args: []string{"web-1", "echo ok", "--script-file", missingScript, "--shell", "bash", "--no-daemon"},
		},
	}

	var wantHint string
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, _, _ := rootCommandForTest(t, "web-1")
			cmd.SetArgs(tt.args)

			err := cmd.Execute()
			var cmdErr *output.CmdError
			if !errors.As(err, &cmdErr) {
				t.Fatalf("expected output.CmdError, got %v", err)
			}
			if !strings.Contains(cmdErr.Hint, "read script file") {
				t.Fatalf("hint = %q, want read script file", cmdErr.Hint)
			}
			if wantHint == "" {
				wantHint = cmdErr.Hint
			} else if cmdErr.Hint != wantHint {
				t.Fatalf("shortcut hint = %q, want canonical hint %q", cmdErr.Hint, wantHint)
			}
		})
	}
}

func TestRootCommandPrefersExistingSubcommand(t *testing.T) {
	cmd, out, _ := rootCommandForTest(t, "version")
	cmd.SetArgs([]string{"--pretty", "version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("version command failed: %v", err)
	}
	if got := out.String(); !strings.HasPrefix(got, "sshq ") {
		t.Fatalf("version stdout = %q, want sshq prefix", got)
	}
}

func TestVersionJSONEnvelope(t *testing.T) {
	cmd, out, _ := rootCommandForTest(t)
	cmd.SetArgs([]string{"--json", "version"})

	if err := cmd.Execute(); err != nil {
		t.Fatalf("version command failed: %v", err)
	}

	var env struct {
		Data struct {
			Version string `json:"version"`
			Commit  string `json:"commit"`
			Date    string `json:"date"`
		} `json:"data"`
	}
	if err := json.Unmarshal(out.Bytes(), &env); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, out.String())
	}
	if env.Data.Version == "" {
		t.Fatalf("version data = %+v", env.Data)
	}
}

func TestRecvExecFramesJSONEnvelope(t *testing.T) {
	tests := []struct {
		name     string
		code     int
		wantErr  bool
		wantCode int
	}{
		{name: "success", code: 0, wantCode: 0},
		{name: "remote non-zero", code: 3, wantErr: true, wantCode: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			clientConn, serverConn := net.Pipe()
			clientConn.SetDeadline(time.Now().Add(5 * time.Second))
			go func() {
				defer serverConn.Close()
				_ = ipc.Send(serverConn, ipc.Frame{Type: "stdout", Data: "hello\n"})
				_ = ipc.Send(serverConn, ipc.Frame{Type: "exit", Code: tt.code})
			}()

			out := &bytes.Buffer{}
			w := output.New(out, &bytes.Buffer{}, output.WithJSON())
			err := recvExecFrames(w, clientConn, "web-1")
			clientConn.Close()

			var exitErr *exec.ExitError
			if tt.wantErr != errors.As(err, &exitErr) {
				t.Fatalf("error = %v, want remote exit error=%v", err, tt.wantErr)
			}

			var env struct {
				ExitCode int `json:"exit_code"`
				Data     struct {
					Alias    string  `json:"alias"`
					ExitCode *int    `json:"exit_code"`
					Host     *string `json:"host"`
					Stdout   string  `json:"stdout"`
				} `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &env); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, out.String())
			}
			if env.ExitCode != tt.wantCode {
				t.Fatalf("envelope = %+v, want exit_code=%d", env, tt.wantCode)
			}
			if env.Data.ExitCode != nil || env.Data.Host != nil || env.Data.Alias != "web-1" {
				t.Fatalf("exec data schema = %+v", env.Data)
			}
			if env.Data.Stdout != "hello\n" {
				t.Fatalf("data.stdout = %q, want hello", env.Data.Stdout)
			}
		})
	}
}

func TestRecvExecFramesConnectionLostAfterCommandSentIsIndeterminate(t *testing.T) {
	clientConn, serverConn := net.Pipe()
	clientConn.SetDeadline(time.Now().Add(5 * time.Second))
	go func() {
		_ = ipc.Send(serverConn, ipc.Frame{Type: "stdout", Data: "started\n"})
		_ = serverConn.Close()
	}()

	w := output.New(&bytes.Buffer{}, &bytes.Buffer{}, output.WithJSON())
	err := recvExecFrames(w, clientConn, "web-1")
	_ = clientConn.Close()

	ce := requireLostResult(t, err)
	if !strings.Contains(ce.Hint, "local daemon connection lost") || !strings.Contains(ce.Hint, "stdout: 8 bytes") || strings.Contains(ce.Hint, "started") {
		t.Fatalf("unexpected disconnect hint %q", ce.Hint)
	}
}

func rootCommandForTest(t *testing.T, aliases ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config")
	var cfg strings.Builder
	for _, alias := range aliases {
		cfg.WriteString("Host " + alias + "\n")
		cfg.WriteString("  HostName 192.0.2.10\n")
		cfg.WriteString("  User tester\n")
	}
	if err := os.WriteFile(cfgPath, []byte(cfg.String()), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SSHQ_CONFIG", cfgPath)
	t.Setenv(remote.CachePathEnv, filepath.Join(dir, "profiles.json"))

	out := &bytes.Buffer{}
	errOut := &bytes.Buffer{}
	cmd := NewRootCommand()
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	return cmd, out, errOut
}

func TestRawFlagValidation(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{name: "raw with json", args: []string{"exec", "web-1", "hostname", "--raw", "--json"}},
		{name: "raw with pretty", args: []string{"exec", "web-1", "hostname", "--raw", "--pretty"}},
		{name: "raw outside exec", args: []string{"ls", "--raw"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd, _, _ := rootCommandForTest(t, "web-1")
			cmd.SetArgs(tt.args)
			err := cmd.Execute()

			var cmdErr *output.CmdError
			if !errors.As(err, &cmdErr) {
				t.Fatalf("error = %v, want CmdError", err)
			}
			if cmdErr.Code != output.CodeInvalidUsage {
				t.Fatalf("error.code = %q, want %q", cmdErr.Code, output.CodeInvalidUsage)
			}
		})
	}
}
