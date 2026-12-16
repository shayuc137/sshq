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

	"github.com/shayuc137/sshq/internal/config"
	"github.com/shayuc137/sshq/internal/ipc"
	"github.com/shayuc137/sshq/internal/output"
)

// clusterFrame builds the {type:"cluster"} envelope the daemon streams per host.
func clusterFrame(t *testing.T, cf ipc.ClusterFrame) ipc.Frame {
	t.Helper()
	b, err := json.Marshal(cf)
	if err != nil {
		t.Fatal(err)
	}
	return ipc.Frame{Type: "cluster", Payload: b}
}

func resultFrame(t *testing.T, s ipc.ClusterSummary) ipc.Frame {
	t.Helper()
	f, err := ipc.MakeResultFrame(s)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// runRecvCluster streams frames over an in-memory pipe into recvClusterFrames
// and returns the captured stdout/stderr plus its result.
func runRecvCluster(t *testing.T, jsonMode bool, frames ...ipc.Frame) (out, errOut *bytes.Buffer, err error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	outBuf := &bytes.Buffer{}
	errBuf := &bytes.Buffer{}
	var w *output.Writer
	if jsonMode {
		w = output.New(outBuf, errBuf, output.WithJSON())
	} else {
		w = output.New(outBuf, errBuf, output.WithPretty())
	}

	// Safety net so a malformed scenario fails fast instead of hanging.
	clientConn.SetDeadline(time.Now().Add(5 * time.Second))

	go func() {
		defer serverConn.Close()
		for _, f := range frames {
			if e := ipc.Send(serverConn, f); e != nil {
				return
			}
		}
	}()

	err = recvClusterFrames(w, clientConn)
	clientConn.Close()
	return outBuf, errBuf, err
}

type clusterEnvelope struct {
	ExitCode *int `json:"exit_code"`
	Data     struct {
		Results []struct {
			Alias    string `json:"alias"`
			Stdout   string `json:"stdout"`
			Stderr   string `json:"stderr"`
			ExitCode *int   `json:"exit_code"`
			Error    string `json:"error"`
		} `json:"results"`
		Summary ipc.ClusterSummary `json:"summary"`
	} `json:"data"`
}

func TestRecvClusterFramesMultiHostJSON(t *testing.T) {
	out, _, err := runRecvCluster(t, true,
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "stdout", Data: "out1"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "exit", Code: 0}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "stdout", Data: "out2"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "exit", Code: 0}),
		resultFrame(t, ipc.ClusterSummary{Total: 2, Success: 2, Failed: 0}),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	var env clusterEnvelope
	if e := json.Unmarshal(out.Bytes(), &env); e != nil {
		t.Fatalf("invalid JSON output: %v\n%s", e, out.String())
	}
	if env.ExitCode != nil {
		t.Errorf("envelope unexpectedly contains exit_code = %d", *env.ExitCode)
	}
	if len(env.Data.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(env.Data.Results))
	}
	if env.Data.Results[0].Alias != "web1" || env.Data.Results[0].Stdout != "out1" {
		t.Errorf("result[0] = %+v", env.Data.Results[0])
	}
	if env.Data.Results[1].Alias != "web2" || env.Data.Results[1].Stdout != "out2" {
		t.Errorf("result[1] = %+v", env.Data.Results[1])
	}
	if env.Data.Summary.Success != 2 || env.Data.Summary.Total != 2 {
		t.Errorf("summary = %+v", env.Data.Summary)
	}
}

func TestClusterPrettyIncludesRemoteStderr(t *testing.T) {
	exitCode := 1
	result := clusterResult{
		Results: []clusterHostResult{{Alias: "win", Stderr: "找不到命令", ExitCode: &exitCode}},
		Summary: ipc.ClusterSummary{Total: 1, Failed: 1},
	}
	if got := result.Pretty(); !strings.Contains(got, "[win] stderr: 找不到命令") {
		t.Fatalf("pretty output omitted stderr: %q", got)
	}
}

func TestRecvClusterFramesNonZeroExitJSON(t *testing.T) {
	out, _, err := runRecvCluster(t, true,
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "exit", Code: 0}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "exit", Code: 3}),
		resultFrame(t, ipc.ClusterSummary{Total: 2, Success: 1, Failed: 1}),
	)

	var badNews *output.BadNewsError
	if !errors.As(err, &badNews) || badNews.ProcessExitCode() != 1 {
		t.Fatalf("expected unchanged process exit status 1, got %v", err)
	}

	var env clusterEnvelope
	if e := json.Unmarshal(out.Bytes(), &env); e != nil {
		t.Fatalf("invalid JSON output: %v", e)
	}
	if env.ExitCode != nil {
		t.Fatalf("envelope unexpectedly contains exit_code=%d", *env.ExitCode)
	}
	if env.Data.Results[1].ExitCode == nil || *env.Data.Results[1].ExitCode != 3 {
		t.Fatalf("data.results[1].exit_code = %v, want 3", env.Data.Results[1].ExitCode)
	}
}

func TestRecvClusterFramesPartialFailureJSON(t *testing.T) {
	out, _, err := runRecvCluster(t, true,
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "stdout", Data: "ok"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "exit", Code: 0}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "error", Hint: "connect refused"}),
		resultFrame(t, ipc.ClusterSummary{Total: 2, Success: 1, Failed: 1}),
	)

	var badNews *output.BadNewsError
	if !errors.As(err, &badNews) || badNews.ProcessExitCode() != 1 {
		t.Fatalf("expected bad-news process status 1 on partial failure, got %v", err)
	}

	var env clusterEnvelope
	if e := json.Unmarshal(out.Bytes(), &env); e != nil {
		t.Fatalf("invalid JSON output: %v", e)
	}
	if len(env.Data.Results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(env.Data.Results))
	}
	if env.ExitCode != nil {
		t.Fatalf("envelope unexpectedly contains exit_code=%d", *env.ExitCode)
	}
	var web2 *struct {
		Alias    string `json:"alias"`
		Stdout   string `json:"stdout"`
		Stderr   string `json:"stderr"`
		ExitCode *int   `json:"exit_code"`
		Error    string `json:"error"`
	}
	for i := range env.Data.Results {
		if env.Data.Results[i].Alias == "web2" {
			web2 = &env.Data.Results[i]
		}
	}
	if web2 == nil || web2.Error != "connect refused" {
		t.Errorf("expected web2 to carry the error, got %+v", web2)
	}
	if web2.ExitCode != nil {
		t.Errorf("failed host exit_code = %d, want null", *web2.ExitCode)
	}
}

func TestClusterHostFailureExitCodeSerializesNull(t *testing.T) {
	data, err := json.Marshal(clusterHostResult{Alias: "offline", Error: "connect refused"})
	if err != nil {
		t.Fatal(err)
	}
	var result map[string]any
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatal(err)
	}
	exitCode, ok := result["exit_code"]
	if !ok {
		t.Fatalf("exit_code missing from %s", data)
	}
	if exitCode != nil {
		t.Fatalf("exit_code = %v, want null", exitCode)
	}
}

func TestRecvClusterFramesNonZeroExitText(t *testing.T) {
	out, _, err := runRecvCluster(t, false,
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "stdout", Data: "hello"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "exit", Code: 3}),
		resultFrame(t, ipc.ClusterSummary{Total: 1, Success: 0, Failed: 1}),
	)

	var badNews *output.BadNewsError
	if !errors.As(err, &badNews) || badNews.ProcessExitCode() != 1 {
		t.Fatalf("expected bad-news process status 1 on non-zero exit, got %v", err)
	}
	if !strings.Contains(out.String(), "[web1] hello") {
		t.Errorf("stdout missing host output: %q", out.String())
	}
	if !strings.Contains(out.String(), "[web1] exit=3") {
		t.Errorf("stdout missing exit notice: %q", out.String())
	}
}

func TestRecvClusterFramesEmptyResults(t *testing.T) {
	out, _, err := runRecvCluster(t, false,
		resultFrame(t, ipc.ClusterSummary{Total: 0, Success: 0, Failed: 0}),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out.String(), "total=0 success=0 failed=0") {
		t.Errorf("expected summary line, got %q", out.String())
	}
}

func TestRecvClusterFramesErrorFrame(t *testing.T) {
	_, _, err := runRecvCluster(t, false,
		ipc.Frame{Type: "error", Hint: "daemon exploded", Action: "restart daemon"},
	)
	var ce *output.CmdError
	if !errors.As(err, &ce) {
		t.Fatalf("expected *output.CmdError, got %v", err)
	}
	if ce.Hint != "daemon exploded" || ce.Action != "restart daemon" {
		t.Errorf("error frame not propagated: %+v", ce)
	}
	if ce.Code != output.CodeInternalError {
		t.Errorf("legacy error frame code = %q, want %q", ce.Code, output.CodeInternalError)
	}
}

func TestRecvClusterFramesErrorFramePreservesCode(t *testing.T) {
	_, _, err := runRecvCluster(t, false,
		ipc.Frame{Type: "error", Code: output.CodePolicyBlocked, Hint: "blocked", Action: "grant access"},
	)
	var ce *output.CmdError
	if !errors.As(err, &ce) {
		t.Fatalf("expected *output.CmdError, got %v", err)
	}
	if ce.Code != output.CodePolicyBlocked {
		t.Fatalf("error frame code = %q, want %q", ce.Code, output.CodePolicyBlocked)
	}
}

func TestRecvClusterFramesMultiHostText(t *testing.T) {
	out, _, err := runRecvCluster(t, false,
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "stdout", Data: "out1"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web1", Type: "exit", Code: 0}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "stdout", Data: "out2"}),
		clusterFrame(t, ipc.ClusterFrame{Alias: "web2", Type: "exit", Code: 0}),
		resultFrame(t, ipc.ClusterSummary{Total: 2, Success: 2, Failed: 0}),
	)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	s := out.String()
	if !strings.Contains(s, "[web1] out1") || !strings.Contains(s, "[web2] out2") {
		t.Errorf("stdout missing host lines: %q", s)
	}
	if !strings.Contains(s, "total=2 success=2 failed=0") {
		t.Errorf("stdout missing summary line: %q", s)
	}
}

func TestResolveClusterAliasesHostsFlag(t *testing.T) {
	store := clusterStoreForTest(t, `
Host web-1
    HostName 192.0.2.10
Host web-2
    HostName 192.0.2.11
Host web-3
    HostName 192.0.2.12
`)

	aliases, err := resolveClusterAliases(store, "web-1, web-2, web-1", "", "", false)
	if err != nil {
		t.Fatalf("resolveClusterAliases returned error: %v", err)
	}
	want := []string{"web-1", "web-2"}
	if !sameAliases(aliases, want) {
		t.Fatalf("aliases = %v, want %v", aliases, want)
	}
}

func TestResolveClusterAliasesHostsFlagMutuallyExclusive(t *testing.T) {
	store := clusterStoreForTest(t, "Host web-1\n    HostName 192.0.2.10\n")

	_, err := resolveClusterAliases(store, "web-1", "", "", true)
	var cmdErr *output.CmdError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("expected output.CmdError, got %v", err)
	}
	if !strings.Contains(cmdErr.Hint, "--hosts cannot be combined") {
		t.Fatalf("hint = %q, want --hosts mutual exclusion", cmdErr.Hint)
	}
}

func TestResolveClusterAliasesHostsFlagMissingAliases(t *testing.T) {
	store := clusterStoreForTest(t, "Host web-1\n    HostName 192.0.2.10\n")

	_, err := resolveClusterAliases(store, "web-1,missing,ghost", "", "", false)
	var cmdErr *output.CmdError
	if !errors.As(err, &cmdErr) {
		t.Fatalf("expected output.CmdError, got %v", err)
	}
	if !strings.Contains(cmdErr.Hint, "missing") || !strings.Contains(cmdErr.Hint, "ghost") {
		t.Fatalf("hint = %q, want all missing aliases", cmdErr.Hint)
	}
}

func TestResolveClusterAliasesEnvironmentFilter(t *testing.T) {
	store := clusterStoreForTest(t, `
# sshq:environment=development
Host web-1
    HostName 192.0.2.10
# sshq:environment=production
Host web-2
    HostName 192.0.2.11
`)

	aliases, err := resolveClusterAliases(store, "", "", "development", false)
	if err != nil {
		t.Fatalf("resolveClusterAliases returned error: %v", err)
	}
	want := []string{"web-1"}
	if !sameAliases(aliases, want) {
		t.Fatalf("aliases = %v, want %v", aliases, want)
	}
}

func clusterStoreForTest(t *testing.T, raw string) *config.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
		t.Fatal(err)
	}
	store, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func sameAliases(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}
