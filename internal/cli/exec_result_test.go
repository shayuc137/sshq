package cli

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shayuc137/sshq/internal/exec"
	"github.com/shayuc137/sshq/internal/ipc"
	"github.com/shayuc137/sshq/internal/output"
	"github.com/shayuc137/sshq/internal/policy"
	"github.com/shayuc137/sshq/internal/pool"
	"github.com/shayuc137/sshq/internal/remote"
	"github.com/shayuc137/sshq/internal/sshclient"
	"golang.org/x/crypto/ssh"
)

type execPeer func(net.Conn, ssh.Channel)

func execClient(t *testing.T, peer execPeer) *sshclient.Client {
	t.Helper()
	return execClientWithReply(t, func(conn net.Conn, ch ssh.Channel, req *ssh.Request) {
		req.Reply(true, nil)
		peer(conn, ch)
	})
}

func execClientWithReply(t *testing.T, reply func(net.Conn, ssh.Channel, *ssh.Request)) *sshclient.Client {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		conn, err := ln.Accept()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, channels, reqs, err := ssh.NewServerConn(conn, cfg)
		if err != nil {
			t.Error(err)
			return
		}
		go ssh.DiscardRequests(reqs)
		for incoming := range channels {
			ch, requests, err := incoming.Accept()
			if err != nil {
				t.Error(err)
				return
			}
			for req := range requests {
				if req.Type != "exec" {
					req.Reply(false, nil)
					continue
				}
				reply(conn, ch, req)
				ch.Close()
				break
			}
		}
	}()
	raw, err := ssh.Dial("tcp", ln.Addr().String(), &ssh.ClientConfig{
		User: "tester", HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		raw.Close()
		<-done
	})
	return &sshclient.Client{Client: raw}
}

func sendStatus(ch ssh.Channel, code uint32) {
	ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Code uint32 }{code}))
}

func dropExec(conn net.Conn, ch ssh.Channel) {
	io.WriteString(ch, "private")
	io.WriteString(ch.Stderr(), "secret")
	// Wait for the client's reply so the TCP close cannot race delivery.
	ch.SendRequest("sync", true, nil)
	conn.Close()
}

func requireLostResult(t *testing.T, err error) *output.CmdError {
	t.Helper()
	var ce *output.CmdError
	if !errors.As(err, &ce) || ce.Code != output.CodeResultIndeterminate || ce.ProcessExitCode() != 2 {
		t.Fatalf("expected result_indeterminate and process exit 2, got %v", err)
	}
	if !strings.HasPrefix(ce.Action, "verify remote state") || strings.Contains(ce.Action, "--no-daemon") || strings.Contains(ce.Action, "retry or") {
		t.Errorf("unsafe action %q", ce.Action)
	}
	if strings.Contains(ce.Hint, "private") || strings.Contains(ce.Hint, "secret") {
		t.Fatalf("remote output leaked into error")
	}
	return ce
}

func TestExecLostResult(t *testing.T) {
	for name, peer := range map[string]execPeer{
		"TCP drop": dropExec,
		"no status": func(_ net.Conn, ch ssh.Channel) {
			io.WriteString(ch, "private")
			io.WriteString(ch.Stderr(), "secret")
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			r, err := exec.RunBuffered(ctx, execClient(t, peer), "test")
			if r != nil {
				t.Fatalf("exit_code=%d stdout_bytes=%d stderr_bytes=%d err=%v", r.ExitCode, len(r.Stdout), len(r.Stderr), err)
			}
			ce := requireLostResult(t, runErrorToOutput(err))
			if strings.Contains(ce.Hint, "remote command exited") {
				t.Errorf("unexpected claim of exit in %q", ce.Hint)
			}
			for _, want := range []string{
				"no exit status received", "SSH connection", "closed the session", "may have", "fully", "partly",
				"still be running", "unknown", "received stdout: 7 bytes", "stderr: 6 bytes",
			} {
				if !strings.Contains(ce.Hint, want) {
					t.Errorf("missing %q in %q", want, ce.Hint)
				}
			}
		})
	}
}

func TestExecOutputLimit(t *testing.T) {
	for _, tc := range []struct {
		mib    int
		code   uint32
		script bool
	}{
		{10, 0, false}, {11, 0, false}, {11, 3, false}, {16, 0, false}, {11, 3, true},
	} {
		t.Run(fmt.Sprintf("%dMiB_exit%d_script%t", tc.mib, tc.code, tc.script), func(t *testing.T) {
			client := execClient(t, func(_ net.Conn, ch ssh.Channel) {
				var w io.Writer = ch
				if tc.script {
					w = ch.Stderr()
				}
				w.Write(bytes.Repeat([]byte("x"), tc.mib<<20))
				sendStatus(ch, tc.code)
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			var r *exec.Result
			var err error
			if tc.script {
				r, err = exec.RunScriptBuffered(ctx, client, []byte("test"), "sh")
			} else {
				r, err = exec.RunBuffered(ctx, client, "test")
			}
			if tc.mib == 10 {
				if err != nil || r.ExitCode != 0 || len(r.Stdout) != exec.MaxBufferedBytes {
					t.Fatalf("exact limit rejected: %v", err)
				}
				return
			}
			if r != nil {
				t.Fatalf("exit_code=%d stdout_bytes=%d stderr_bytes=%d err=%v", r.ExitCode, len(r.Stdout), len(r.Stderr), err)
			}
			ce := requireLostResult(t, runErrorToOutput(err))
			if !strings.Contains(ce.Hint, fmt.Sprintf("exit code %d", tc.code)) || !strings.Contains(ce.Hint, "10 MiB") || !strings.Contains(ce.Hint, "not returned") {
				t.Errorf("incomplete hint %q", ce.Hint)
			}
			for _, want := range []string{"redirect", "remote file", "sshq cp", "again"} {
				if !strings.Contains(ce.Action, want) {
					t.Errorf("missing %q in %q", want, ce.Action)
				}
			}
		})
	}
}

func TestExecScriptEarlyExit(t *testing.T) {
	script := bytes.Repeat([]byte("# padding\n"), 600000)
	for _, code := range []int{0, 3, -1} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("exit%d_stream%t", code, stream), func(t *testing.T) {
				client := execClient(t, func(_ net.Conn, ch ssh.Channel) {
					io.CopyN(io.Discard, ch, 10)
					io.WriteString(ch, "done")
					if code >= 0 {
						sendStatus(ch, uint32(code))
					}
				})
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				got := -1
				var out strings.Builder
				var err error
				if stream {
					got, err = exec.RunScript(ctx, client, script, "bash", &out, io.Discard)
				} else {
					var r *exec.Result
					r, err = exec.RunScriptBuffered(ctx, client, script, "bash")
					if r != nil {
						got = r.ExitCode
						out.WriteString(r.Stdout)
					}
				}
				if code == -1 {
					if got != -1 || err == nil || !strings.Contains(err.Error(), "unknown") {
						t.Fatalf("missing status: exit_code=%d err=%v", got, err)
					}
				} else if err != nil || got != code || out.String() != "done" {
					t.Fatalf("exit_code=%d stdout=%q err=%v, want %d and done", got, out.String(), err, code)
				}
			})
		}
	}
}

func TestExecStreamingStatus(t *testing.T) {
	for _, shell := range []string{"", "powershell"} {
		t.Run("missing_"+shell, func(t *testing.T) {
			client := execClient(t, dropExec)
			var code int
			var err error
			if shell == "" {
				code, err = exec.Run(t.Context(), client, "test", io.Discard, io.Discard)
			} else {
				code, err = exec.RunScript(t.Context(), client, []byte("test"), shell, io.Discard, io.Discard)
			}
			if err == nil || code != -1 {
				t.Fatalf("exit_code=%d err=%v", code, err)
			}
		})
	}
	t.Run("signal", func(t *testing.T) {
		client := execClient(t, func(_ net.Conn, ch ssh.Channel) {
			ch.SendRequest("exit-signal", false, ssh.Marshal(struct {
				Signal        string
				Core          bool
				Message, Lang string
			}{Signal: "KILL"}))
		})
		code, err := exec.Run(t.Context(), client, "test", io.Discard, io.Discard)
		if err != nil || code != 137 {
			t.Fatalf("exit_code=%d err=%v", code, err)
		}
	})
}

func execDaemon(t *testing.T, peers map[string]execPeer) *daemonContext {
	t.Helper()
	cache, err := remote.NewCache(time.Hour, remote.WithCachePath(filepath.Join(t.TempDir(), "profiles.json")))
	if err != nil {
		t.Fatal(err)
	}
	var cfg strings.Builder
	clients := make(map[string]*sshclient.Client)
	for alias, peer := range peers {
		host := alias + ".test"
		fmt.Fprintf(&cfg, "Host %s\n HostName %s\n Port 22\n User tester\n", alias, host)
		cache.Put(host, "22", &remote.Profile{OS: remote.Linux, Shell: remote.Sh, DetectedAt: time.Now().Unix()})
		clients[host] = execClient(t, peer)
	}
	p := pool.New(time.Minute)
	p.DialFunc = func(_ context.Context, cfg sshclient.ConnConfig) (*sshclient.Client, error) {
		return clients[cfg.Host], nil
	}
	t.Cleanup(func() { p.CloseAll() })
	return &daemonContext{store: clusterStoreForTest(t, cfg.String()), pool: p, checker: policy.NewChecker(nil, nil), cache: cache}
}

func execPipe(t *testing.T, send func(net.Conn)) net.Conn {
	t.Helper()
	client, server := net.Pipe()
	client.SetDeadline(time.Now().Add(30 * time.Second))
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer server.Close()
		send(server)
	}()
	t.Cleanup(func() {
		client.Close()
		<-done
	})
	return client
}

func TestExecClusterLostResult(t *testing.T) {
	dc := execDaemon(t, map[string]execPeer{
		"bad": dropExec,
		"good": func(_ net.Conn, ch ssh.Channel) {
			io.WriteString(ch, "ok")
			sendStatus(ch, 0)
		},
	})
	conn := execPipe(t, func(c net.Conn) {
		dc.handleClusterExec(c, json.RawMessage(`{"aliases":["bad","good"],"command":"test"}`))
	})
	var out bytes.Buffer
	err := recvClusterFrames(output.New(&out, io.Discard, output.WithJSON()), conn)
	var env clusterEnvelope
	if !errors.As(err, new(*output.BadNewsError)) || json.Unmarshal(out.Bytes(), &env) != nil || len(env.Data.Results) != 2 {
		t.Fatalf("cluster response %s, err=%v", out.String(), err)
	}
	bad, good := env.Data.Results[0], env.Data.Results[1]
	if bad.Alias != "bad" || bad.ExitCode != nil || !strings.Contains(out.String(), `"exit_code":null`) ||
		!strings.Contains(bad.Error, "unknown") || !strings.Contains(bad.Error, "stdout: 7 bytes") ||
		strings.Contains(out.String(), "private") || strings.Contains(out.String(), "secret") {
		t.Errorf("lost result: %s", out.String())
	}
	if good.Alias != "good" || good.ExitCode == nil || *good.ExitCode != 0 || good.Stdout != "ok" || good.Error != "" || env.Data.Summary.Success != 1 || env.Data.Summary.Failed != 1 {
		t.Errorf("healthy host or summary: %s", out.String())
	}
}

func TestExecDaemonLostResult(t *testing.T) {
	for _, script := range []bool{false, true} {
		t.Run(fmt.Sprintf("script%t", script), func(t *testing.T) {
			dc := execDaemon(t, map[string]execPeer{"web": dropExec})
			conn := execPipe(t, func(c net.Conn) {
				if script {
					raw, _ := json.Marshal(ipc.ScriptPayload{Alias: "web", Script: []byte("test")})
					dc.handleScript(c, raw)
				} else {
					raw, _ := json.Marshal(ipc.ExecPayload{Alias: "web", Command: "test"})
					dc.handleExec(c, raw)
				}
			})
			var out bytes.Buffer
			err := recvExecFrames(output.New(&out, io.Discard, output.WithJSON()), conn, "web")
			ce := requireLostResult(t, err)
			if out.Len() != 0 || !strings.Contains(ce.Hint, "stdout: 7 bytes") || !strings.Contains(ce.Hint, "stderr: 6 bytes") {
				t.Fatalf("unexpected response: %s, %v", out.String(), err)
			}
		})
	}
}

func TestExecStreamingWriteFailure(t *testing.T) {
	client := execClient(t, func(_ net.Conn, ch ssh.Channel) {
		io.WriteString(ch, "private")
		sendStatus(ch, 3)
	})
	r, w := io.Pipe()
	r.CloseWithError(errors.New("secret"))
	defer w.Close()
	code, err := exec.Run(t.Context(), client, "test", w, io.Discard)
	if code != -1 || err == nil || strings.Contains(err.Error(), "secret") ||
		!strings.Contains(err.Error(), "may have") || !strings.Contains(err.Error(), "unknown") || !strings.Contains(err.Error(), "output write failed") {
		t.Fatalf("exit_code=%d err=%v", code, err)
	}
}

func TestExecDaemonLargeOutput(t *testing.T) {
	// Both streams straddle a 1 MiB boundary inside a UTF-8 rune.
	const mib = 1 << 20
	exactLimit := strings.Repeat("x", mib-1) + "中文" + strings.Repeat("a", 9*mib-5)
	escaped := strings.Repeat("\x00", mib-2) + "中文" + strings.Repeat("<", mib)
	t.Run("exec", func(t *testing.T) {
		conn := execPipe(t, func(c net.Conn) {
			sendExecResultFrames(c, &exec.Result{Stdout: exactLimit, Stderr: escaped, ExitCode: 3})
		})
		var out, diag bytes.Buffer
		err := recvExecFrames(output.New(&out, &diag, output.WithPretty()), conn, "web")
		var status *exec.ExitError
		if !errors.As(err, &status) || status.Code != 3 || out.String() != exactLimit || diag.String() != escaped {
			t.Fatalf("stdout_bytes=%d stderr_bytes=%d err=%v", out.Len(), diag.Len(), err)
		}
	})
	t.Run("cluster", func(t *testing.T) {
		dc := execDaemon(t, map[string]execPeer{"web": func(_ net.Conn, ch ssh.Channel) {
			io.WriteString(ch, escaped)
			io.WriteString(ch.Stderr(), exactLimit[:mib+16]+"\n\n")
			sendStatus(ch, 0)
		}})
		conn := execPipe(t, func(c net.Conn) {
			dc.handleClusterExec(c, json.RawMessage(`{"aliases":["web"],"command":"test"}`))
		})
		var out bytes.Buffer
		err := recvClusterFrames(output.New(&out, io.Discard, output.WithJSON()), conn)
		var env clusterEnvelope
		if err != nil || json.Unmarshal(out.Bytes(), &env) != nil || len(env.Data.Results) != 1 {
			t.Fatalf("cluster response bytes=%d err=%v", out.Len(), err)
		}
		got := env.Data.Results[0]
		if got.Alias != "web" || got.Stdout != escaped || got.Stderr != exactLimit[:mib+16]+"\n" || got.ExitCode == nil || *got.ExitCode != 0 {
			t.Fatalf("alias=%s stdout_bytes=%d stderr_bytes=%d exit=%v", got.Alias, len(got.Stdout), len(got.Stderr), got.ExitCode)
		}
	})
}

func TestExecClusterIPCDisconnect(t *testing.T) {
	conn := execPipe(t, func(net.Conn) {})
	ce := requireLostResult(t, recvClusterFrames(output.New(io.Discard, io.Discard), conn))
	if !strings.Contains(ce.Hint, "local daemon connection lost") {
		t.Fatalf("unexpected disconnect hint %q", ce.Hint)
	}
}

func TestExecStartFailure(t *testing.T) {
	for _, rejected := range []bool{true, false} {
		for _, script := range []bool{false, true} {
			t.Run(fmt.Sprintf("rejected%t_script%t", rejected, script), func(t *testing.T) {
				client := execClientWithReply(t, func(conn net.Conn, _ ssh.Channel, req *ssh.Request) {
					if rejected {
						req.Reply(false, nil)
					} else {
						conn.Close()
					}
				})
				var err error
				if script {
					_, err = exec.RunScriptBuffered(t.Context(), client, []byte("test"), "sh")
				} else {
					_, err = exec.RunBuffered(t.Context(), client, "test")
				}
				if err == nil {
					t.Fatal("expected a start error")
				}
				ce := requireLostResult(t, runErrorToOutput(err))
				if rejected {
					if !strings.Contains(ce.Hint, "rejected") || !strings.Contains(ce.Hint, "did not start") || strings.Contains(ce.Hint, "may have") {
						t.Fatalf("unexpected rejection hint %q", ce.Hint)
					}
				} else if !strings.Contains(ce.Hint, "may have") || !strings.Contains(ce.Hint, "unknown") ||
					!strings.Contains(ce.Hint, "EOF") || strings.Contains(ce.Hint, "did not start") {
					t.Fatalf("unexpected transport failure hint %q", ce.Hint)
				}
			})
		}
	}
}

func TestExecDropAfterOutputLimit(t *testing.T) {
	client := execClient(t, func(conn net.Conn, ch ssh.Channel) {
		// Leave more than an SSH channel window beyond the cap. The
		// client may still have unread data when the transport drops.
		if _, err := ch.Write(make([]byte, 16<<20)); err != nil {
			t.Errorf("send large output: %v", err)
			return
		}
		dropExec(conn, ch)
	})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	r, err := exec.RunBuffered(ctx, client, "test")
	if r != nil || err == nil {
		t.Fatalf("expected no result and a disconnect error, got err=%v", err)
	}
	ce := requireLostResult(t, runErrorToOutput(err))
	_, counts, _ := strings.Cut(ce.Hint, "stdout: ")
	var received int
	if _, err := fmt.Sscanf(counts, "%d bytes", &received); err != nil || received <= exec.MaxBufferedBytes ||
		strings.Contains(ce.Hint, "finished") || !strings.Contains(ce.Hint, "unknown") {
		t.Fatalf("disconnect after overflow: %q", ce.Hint)
	}
}

// A command that never stops printing hits the limit first and the deadline
// second. Advising a longer timeout alone would only repeat the transfer.
func TestExecTimeoutAfterOutputLimit(t *testing.T) {
	client := execClient(t, func(_ net.Conn, ch ssh.Channel) {
		chunk := bytes.Repeat([]byte("x"), 1<<20)
		for {
			if _, err := ch.Write(chunk); err != nil {
				return
			}
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r, err := exec.RunBuffered(ctx, client, "test")
	if r != nil || err == nil {
		t.Fatalf("expected a timeout without a result, got err=%v", err)
	}
	ce := runErrorToOutput(err)
	if ce.Code != output.CodeTimeout || ce.ProcessExitCode() != 2 {
		t.Fatalf("code = %q, process exit = %d", ce.Code, ce.ProcessExitCode())
	}
	if !strings.Contains(ce.Hint, "exceeded the 10 MiB per-stream limit") || !strings.Contains(ce.Hint, "may still be running") {
		t.Errorf("hint = %q", ce.Hint)
	}
	if strings.Contains(ce.Action, "increase --timeout") || !strings.Contains(ce.Action, "remote file") {
		t.Errorf("action = %q", ce.Action)
	}
}

// Fail once before any bytes reach the reader. Subsequent frames can
// still get through if the sender incorrectly continues after the error.
type failFirstFrameConn struct {
	net.Conn
	failed bool
}

func (c *failFirstFrameConn) Write(p []byte) (int, error) {
	if !c.failed {
		c.failed = true
		return 0, io.ErrClosedPipe
	}
	return c.Conn.Write(p)
}

func TestExecDaemonWriteFailure(t *testing.T) {
	for _, stream := range []string{"stdout", "stderr", "cluster"} {
		t.Run(stream, func(t *testing.T) {
			var send func(net.Conn)
			switch stream {
			case "cluster":
				dc := execDaemon(t, map[string]execPeer{"web": func(_ net.Conn, ch ssh.Channel) {
					io.WriteString(ch, "ok")
					sendStatus(ch, 0)
				}})
				send = func(c net.Conn) {
					dc.handleClusterExec(c, json.RawMessage(`{"aliases":["web"],"command":"test"}`))
				}
			default:
				result := &exec.Result{Stdout: "ok"}
				if stream == "stderr" {
					result = &exec.Result{Stderr: "warning"}
				}
				send = func(c net.Conn) { sendExecResultFrames(c, result) }
			}
			conn := execPipe(t, func(c net.Conn) {
				broken := &failFirstFrameConn{Conn: c}
				send(broken)
				if !broken.failed {
					t.Error("no write attempted")
				}
			})
			if msg, err := ipc.Recv(conn); !errors.Is(err, io.EOF) {
				t.Fatalf("expected EOF after failed %s frame, got %s err=%v", stream, msg, err)
			}
		})
	}
}
