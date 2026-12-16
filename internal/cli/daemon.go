package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/shayuc137/sshq/internal/appconfig"
	"github.com/shayuc137/sshq/internal/audit"
	"github.com/shayuc137/sshq/internal/config"
	"github.com/shayuc137/sshq/internal/credential"
	"github.com/shayuc137/sshq/internal/exec"
	"github.com/shayuc137/sshq/internal/ipc"
	"github.com/shayuc137/sshq/internal/output"
	"github.com/shayuc137/sshq/internal/policy"
	"github.com/shayuc137/sshq/internal/pool"
	"github.com/shayuc137/sshq/internal/remote"
	"github.com/shayuc137/sshq/internal/tunnel"
	"github.com/spf13/cobra"
)

const defaultIdleTimeout = 30 * time.Minute
const reapInterval = 60 * time.Second

func newDaemonCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "daemon",
		Short: "Manage the connection pool daemon",
	}
	cmd.AddCommand(
		newDaemonStartCommand(),
		newDaemonStopCommand(),
		newDaemonStatusCommand(),
	)
	return cmd
}

func newDaemonStartCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "start",
		Short: "Start the connection pool daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if ipc.IsRunning() {
				return output.Errorf("daemon already running", "use 'sshq daemon status' to check").WithCode(output.CodeDaemonError)
			}

			store := configFrom(cmd.Context())
			if store == nil {
				return output.Errorf("no SSH config loaded", "check ~/.ssh/config exists").WithCode(output.CodeConfigUnavailable)
			}

			w := writerFrom(cmd.Context())
			return runDaemon(w, store, credentialStoreFrom(cmd.Context()))
		},
	}
}

func newDaemonStopCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop",
		Short: "Stop the daemon",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return sendSimpleAction("shutdown", "daemon stopped", cmd)
		},
	}
}

func newDaemonStatusCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "status",
		Short: "Show daemon status",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			w := writerFrom(cmd.Context())
			conn, err := ipc.Connect()
			if err != nil {
				w.Render(ipc.StatusResponse{Running: false})
				return nil
			}
			defer conn.Close()

			env, _ := ipc.MakeEnvelope("status", nil)
			if err := ipc.Send(conn, env); err != nil {
				return output.Errorf("send status: "+err.Error(), "").WithCode(output.CodeDaemonError)
			}

			msg, err := ipc.Recv(conn)
			if err != nil {
				return output.Errorf("recv status: "+err.Error(), "").WithCode(output.CodeDaemonError)
			}

			var resp ipc.StatusResponse
			json.Unmarshal(msg, &resp)
			w.Render(resp)
			return nil
		},
	}
}

func sendSimpleAction(action, successMsg string, cmd *cobra.Command) error {
	conn, err := ipc.Connect()
	if err != nil {
		return output.Errorf("daemon not running", "").WithCode(output.CodeDaemonError)
	}
	defer conn.Close()

	env, _ := ipc.MakeEnvelope(action, nil)
	if err := ipc.Send(conn, env); err != nil {
		return output.Errorf("send "+action+": "+err.Error(), "").WithCode(output.CodeDaemonError)
	}

	w := writerFrom(cmd.Context())
	w.Success(successMsg)
	return nil
}

// --- daemon server ---

type daemonContext struct {
	store      *config.Store
	storePath  string
	storeMu    sync.RWMutex
	storeInfo  func(string)
	storeMtime time.Time
	storeSize  int64
	storeWarn  sync.Once
	creds      *credential.Store
	appConfig  *appconfig.Config
	appCfgErr  error
	checker    *policy.Checker
	grants     *policy.GrantManager
	auditLog   *audit.Logger
	// auditEnabled tracks whether [audit].enabled is true. When enabled, a nil
	// auditLog means logger initialization failed and auditable operations must
	// fail closed rather than run unaudited. auditCfg is the [audit] section the
	// live logger was built from, used to detect path/max_size changes on reload.
	// auditMu guards auditLog/auditEnabled/auditCfg because reloadAppConfig can
	// swap them while requests run concurrently.
	auditEnabled bool
	auditCfg     appconfig.AuditConfig
	auditMu      sync.Mutex
	pool         *pool.Pool
	cache        *remote.Cache
	tunnels      *tunnel.Registry
	startTime    time.Time
	stopCh       chan struct{}
	stopped      *bool
	stoppedMu    sync.Mutex
}

func runDaemon(w *output.Writer, store *config.Store, creds *credential.Store) error {
	sockPath := ipc.SocketPath()
	os.Remove(sockPath)

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return output.Errorf("listen: "+err.Error(), "").WithCode(output.CodeDaemonError)
	}
	defer ln.Close()
	os.Chmod(sockPath, 0600)

	if err := writePID(); err != nil {
		return output.Errorf("write PID: "+err.Error(), "").WithCode(output.CodeDaemonError)
	}
	defer removePID()
	defer os.Remove(sockPath)

	cache, err := remote.NewCache(remote.DefaultTTL, remote.WithCacheInfo(func(msg string) {
		w.Info("warning: " + msg)
	}))
	if err != nil {
		w.Info("warning: profile cache unavailable: " + err.Error())
	}

	if creds == nil {
		var err error
		creds, err = credential.Open(credential.WithPassphrase(daemonPassphraseProvider()))
		if err != nil {
			w.Info("warning: credential store unavailable: " + err.Error())
		}
	}
	prewarmCredentialPassphrase(w, creds)

	appCfg, appCfgErr := appconfig.Load()
	if appCfgErr != nil {
		w.Info("warning: app config unavailable: " + appCfgErr.Error())
	}
	auditEnabled := audit.Enabled(appCfg)
	var auditCfg appconfig.AuditConfig
	if appCfg != nil {
		auditCfg = appCfg.Audit
	}
	var auditLog *audit.Logger
	if auditEnabled {
		auditLog, err = audit.NewLogger(auditCfg)
		if err != nil {
			// Fail closed: audit is explicitly enabled but the logger could not
			// be created, so refuse to start rather than run unaudited.
			return output.Errorf("audit log unavailable: "+err.Error(), "fix [audit] path or disable audit.enabled").WithCode(output.CodeAuditWriteFailed)
		}
	}
	grants := policy.NewGrantManager()

	stopped := false
	dc := &daemonContext{
		store:        store,
		storePath:    store.Path(),
		storeInfo:    w.Info,
		creds:        creds,
		appConfig:    appCfg,
		appCfgErr:    appCfgErr,
		checker:      policy.NewChecker(appCfg, grants),
		grants:       grants,
		auditLog:     auditLog,
		auditEnabled: auditEnabled,
		auditCfg:     auditCfg,
		pool:         pool.New(defaultIdleTimeout),
		cache:        cache,
		tunnels:      tunnel.NewRegistry(),
		startTime:    time.Now(),
		stopCh:       make(chan struct{}),
		stopped:      &stopped,
	}
	dc.recordStoreState()
	// Close whichever logger is live at shutdown. reloadAppConfig may swap
	// dc.auditLog over the daemon's lifetime (closing the previous one), so the
	// final close must read the current value rather than capture auditLog.
	defer func() {
		logger, _ := dc.auditTarget()
		logger.Close()
	}()

	lastActivity := time.Now()
	var mu sync.Mutex

	w.Success(fmt.Sprintf("daemon started on %s (protocol v%d)", sockPath, ipc.ProtocolVersion))

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	go func() {
		ticker := time.NewTicker(reapInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				dc.pool.Reap()
				dc.grants.Purge()
				mu.Lock()
				idle := time.Since(lastActivity)
				mu.Unlock()
				if idle > defaultIdleTimeout {
					w.Info("idle timeout, shutting down")
					dc.shutdown()
					return
				}
			case <-dc.stopCh:
				return
			}
		}
	}()

	go func() {
		select {
		case <-sigCh:
			dc.shutdown()
		case <-dc.stopCh:
		}
	}()

	go func() {
		<-dc.stopCh
		ln.Close()
	}()

	for {
		conn, err := ln.Accept()
		if err != nil {
			select {
			case <-dc.stopCh:
				dc.tunnels.StopAll()
				dc.pool.CloseAll()
				w.Info("daemon stopped")
				return nil
			default:
				continue
			}
		}

		mu.Lock()
		lastActivity = time.Now()
		mu.Unlock()

		go dc.handleConn(conn)
	}
}

func (dc *daemonContext) shutdown() {
	dc.stoppedMu.Lock()
	defer dc.stoppedMu.Unlock()
	if !*dc.stopped {
		*dc.stopped = true
		close(dc.stopCh)
	}
}

func (dc *daemonContext) handleConn(conn net.Conn) {
	defer conn.Close()

	msg, err := ipc.Recv(conn)
	if err != nil {
		return
	}

	if ipc.DetectV1(msg) {
		ipc.SendError(conn,
			output.CodeDaemonError,
			"protocol v1 is deprecated, upgrade sshq CLI",
			"go install github.com/shayuc137/sshq/cmd/sshq@latest",
		)
		return
	}

	env, err := ipc.ParseEnvelope(msg)
	if err != nil {
		ipc.SendError(conn, output.CodeDaemonError, "invalid request: "+err.Error(), "")
		return
	}

	if env.Version != ipc.ProtocolVersion {
		ipc.SendError(conn,
			output.CodeDaemonError,
			fmt.Sprintf("protocol version mismatch: got %d, want %d", env.Version, ipc.ProtocolVersion),
			"restart daemon so CLI and daemon use the same sshq version",
		)
		return
	}

	dc.route(conn, env)
}

func (dc *daemonContext) route(conn net.Conn, env ipc.Envelope) {
	dc.reloadSSHConfig()
	if err := dc.reloadAppConfig(); err != nil && isSensitiveAction(env.Action) {
		ipc.SendError(conn, output.CodeConfigUnavailable, "app config invalid: "+err.Error(), "fix config.toml, then retry")
		return
	}

	switch env.Action {
	case "exec":
		dc.handleExec(conn, env.Payload)
	case "script":
		dc.handleScript(conn, env.Payload)
	case "transfer":
		dc.handleTransfer(conn, env.Payload)
	case "relay":
		dc.handleRelay(conn, env.Payload)
	case "profile":
		dc.handleProfile(conn, env.Payload)
	case "cluster-exec":
		dc.handleClusterExec(conn, env.Payload)
	case "tunnel-start":
		dc.handleTunnelStart(conn, env.Payload)
	case "tunnel-stop":
		dc.handleTunnelStop(conn, env.Payload)
	case "tunnel-list":
		dc.handleTunnelList(conn)
	case "policy-grant":
		dc.handlePolicyGrant(conn, env.Payload)
	case "policy-revoke":
		dc.handlePolicyRevoke(conn, env.Payload)
	case "policy-list":
		dc.handlePolicyList(conn, env.Payload)
	case "status":
		dc.handleStatus(conn)
	case "shutdown":
		dc.shutdown()
	default:
		ipc.SendError(conn, output.CodeInvalidUsage, "unknown action: "+env.Action, "")
	}
}

// reloadSSHConfig replaces the immutable Store snapshot when the daemon's
// startup config file changes. The pre-load stat is recorded deliberately: if
// another writer wins during Load, the next request observes and loads it.
func (dc *daemonContext) reloadSSHConfig() {
	dc.storeMu.Lock()
	defer dc.storeMu.Unlock()

	if dc.storePath == "" {
		return
	}
	info, err := os.Stat(dc.storePath)
	if err != nil {
		dc.warnStoreReload("ssh config stat failed: " + err.Error())
		return
	}
	if info.ModTime().Equal(dc.storeMtime) && info.Size() == dc.storeSize {
		return
	}

	store, err := config.Load(dc.storePath)
	if err != nil {
		dc.warnStoreReload("ssh config reload failed: " + err.Error())
		return
	}
	dc.store = store
	dc.storeMtime = info.ModTime()
	dc.storeSize = info.Size()
}

func (dc *daemonContext) storeSnapshot() *config.Store {
	dc.storeMu.RLock()
	defer dc.storeMu.RUnlock()
	return dc.store
}

func (dc *daemonContext) recordStoreState() {
	if dc.storePath == "" {
		return
	}
	info, err := os.Stat(dc.storePath)
	if err != nil {
		dc.warnStoreReload("ssh config stat failed: " + err.Error())
		return
	}
	dc.storeMtime = info.ModTime()
	dc.storeSize = info.Size()
}

func (dc *daemonContext) warnStoreReload(msg string) {
	dc.storeWarn.Do(func() {
		if dc.storeInfo != nil {
			dc.storeInfo("warning: " + msg)
		}
	})
}

// reloadAppConfig hot-reloads config.toml on every routed request and
// reconciles BOTH policy and audit state. A parse error or an audit logger that
// cannot be rebuilt is returned to the caller, which fails closed for sensitive
// actions so the daemon never serves audited operations under a stale or broken
// audit configuration.
func (dc *daemonContext) reloadAppConfig() error {
	if dc.appConfig == nil {
		cfg, err := appconfig.Load()
		if err != nil {
			dc.appCfgErr = err
			return err
		}
		dc.appConfig = cfg
		dc.checker.Reload(cfg)
		if err := dc.reconcileAudit(cfg); err != nil {
			dc.appCfgErr = err
			return err
		}
		dc.appCfgErr = nil
		return nil
	}

	changed, err := dc.appConfig.ReloadIfChanged()
	if err != nil {
		dc.appCfgErr = err
		return err
	}
	if changed {
		dc.checker.Reload(dc.appConfig)
		if err := dc.reconcileAudit(dc.appConfig); err != nil {
			dc.appCfgErr = err
			return err
		}
	}
	dc.appCfgErr = nil
	return nil
}

// reconcileAudit brings the live audit logger in line with cfg's [audit]
// section. It opens a logger when audit was just enabled or its path/max_size
// changed, closes it when audit was disabled, and fails closed (returning an
// error, keeping no logger while staying enabled) when a needed logger cannot
// be opened. The swap is done under auditMu so concurrent sendAudit calls see a
// consistent (logger, enabled) pair.
func (dc *daemonContext) reconcileAudit(cfg *appconfig.Config) error {
	enabled := audit.Enabled(cfg)

	dc.auditMu.Lock()
	prevEnabled := dc.auditEnabled
	prevCfg := dc.auditCfg
	prevLog := dc.auditLog
	dc.auditMu.Unlock()

	if !enabled {
		if prevLog != nil {
			prevLog.Close()
		}
		dc.auditMu.Lock()
		dc.auditEnabled = false
		dc.auditLog = nil
		dc.auditCfg = appconfig.AuditConfig{}
		dc.auditMu.Unlock()
		return nil
	}

	// Enabled and unchanged: keep the existing logger.
	if prevEnabled && prevLog != nil && auditConfigEqual(prevCfg, cfg.Audit) {
		return nil
	}

	logger, err := audit.NewLogger(cfg.Audit)
	if err != nil {
		// Fail closed: stay enabled with no logger so sendAudit rejects
		// auditable operations until the operator fixes the config.
		if prevLog != nil {
			prevLog.Close()
		}
		dc.auditMu.Lock()
		dc.auditEnabled = true
		dc.auditLog = nil
		dc.auditCfg = cfg.Audit
		dc.auditMu.Unlock()
		return output.Errorf("audit log unavailable: "+err.Error(), "fix [audit] path or disable audit.enabled").WithCode(output.CodeAuditWriteFailed)
	}

	if prevLog != nil {
		prevLog.Close()
	}
	dc.auditMu.Lock()
	dc.auditEnabled = true
	dc.auditLog = logger
	dc.auditCfg = cfg.Audit
	dc.auditMu.Unlock()
	return nil
}

func auditConfigEqual(a, b appconfig.AuditConfig) bool {
	return boolPtrEqual(a.Enabled, b.Enabled) && a.Path == b.Path && a.MaxSize == b.MaxSize
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func isSensitiveAction(action string) bool {
	switch action {
	case "exec", "script", "transfer", "relay", "cluster-exec", "tunnel-start", "tunnel-stop":
		return true
	default:
		return false
	}
}

func (dc *daemonContext) handleExec(conn net.Conn, raw json.RawMessage) {
	var payload ipc.ExecPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		ipc.SendError(conn, output.CodeInvalidUsage, "invalid exec payload: "+err.Error(), "")
		return
	}
	if !dc.checkDaemonCommand(conn, payload.Alias, payload.Command) {
		return
	}

	store := dc.storeSnapshot()
	host, err := store.Get(payload.Alias)
	if err != nil {
		entry := audit.ExecErrorEntry(payload.Alias, payload.Command, audit.ResultError, 0, audit.SourceDaemon, err)
		if !dc.sendAudit(conn, entry) {
			return
		}
		ipc.SendError(conn, output.CodeHostNotFound, err.Error(), "run 'sshq ls' to see available hosts")
		return
	}

	cfg, credErr := hostToConnConfigWithCredentials(host, store, dc.creds)
	if credErr != nil {
		entry := audit.ExecErrorEntry(payload.Alias, payload.Command, audit.ResultError, 0, audit.SourceDaemon, credErr)
		if !dc.sendAudit(conn, entry) {
			return
		}
		ipc.SendError(conn, output.CodeCredentialError, credentialErrorSummary(credErr), "check credential store integrity and permissions")
		return
	}
	cfg.Timeout = time.Duration(payload.Timeout) * time.Second
	if cfg.Timeout == 0 {
		cfg.Timeout = 30 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), cfg.Timeout)
	defer cancel()

	connectStart := time.Now()
	client, reused, err := dc.pool.GetWithStatus(ctx, payload.Alias, cfg)
	if err != nil {
		entry := audit.ExecErrorEntry(payload.Alias, payload.Command, audit.ResultError, 0, audit.SourceDaemon, err)
		if !dc.sendAudit(conn, entry) {
			return
		}
		ce := connErrorToOutput(err, payload.Alias)
		ipc.SendError(conn, ce.Code, ce.Hint, ce.Action)
		return
	}
	sendDaemonVerbose(conn, payload.Verbose,
		"connection: alias=%s duration=%s daemon reused=%t",
		payload.Alias, verboseDuration(time.Since(connectStart)), reused)

	profile := dc.getProfile(ctx, client, host.HostName, host.Port)
	sendDaemonVerbose(conn, payload.Verbose, "%s", verboseProfile(profile))
	shell := shellForExec(profile, payload.Shell)
	if shell == "" {
		sendDaemonVerbose(conn, payload.Verbose, "shell selected: default")
	} else {
		sendDaemonVerbose(conn, payload.Verbose, "shell selected: %s", shell)
	}

	start := time.Now()
	result, err := exec.RunBufferedWithShell(ctx, client, payload.Command, shell)
	durationMs := time.Since(start).Milliseconds()
	if err != nil {
		entry := audit.ExecErrorEntry(payload.Alias, payload.Command, audit.ResultError, durationMs, audit.SourceDaemon, err)
		if !dc.sendAudit(conn, entry) {
			return
		}
		ce := runErrorToOutput(err)
		ipc.SendError(conn, ce.Code, ce.Hint, ce.Action)
		return
	}
	staleProfile := payload.Shell == "" && invalidateSuspectedStaleProfile(dc.cache, host.HostName, host.Port, profile, result)
	if staleProfile {
		sendDaemonVerbose(conn, payload.Verbose, "shell profile invalidated: alias=%s", payload.Alias)
	}
	normalizeRemoteResult(result, profile, shell)
	if staleProfile {
		result.Stderr = appendStaleProfileHint(result.Stderr, payload.Alias)
	}
	auditResult := audit.ResultSuccess
	if result.ExitCode != 0 {
		auditResult = audit.ResultError
	}
	if !dc.sendAudit(conn, audit.ExecEntry(payload.Alias, payload.Command, auditResult, result.ExitCode, durationMs, audit.SourceDaemon)) {
		return
	}
	sendExecResultFrames(conn, result)
}

// JSON can expand each byte to six bytes. A 1 MiB chunk leaves room
// under ipc.MaxMessageSize for the frame and cluster metadata. Ranging
// over the string splits only at rune boundaries, even with invalid input.
func execOutputChunks(data string) []string {
	const chunkSize = 1 << 20
	var chunks []string
	start := 0
	if len(data) > chunkSize {
		for i := range data {
			if i-start >= chunkSize {
				chunks = append(chunks, data[start:i])
				start = i
			}
		}
	}
	if start < len(data) {
		chunks = append(chunks, data[start:])
	}
	return chunks
}

func sendExecResultFrames(conn net.Conn, result *exec.Result) {
	for _, chunk := range execOutputChunks(result.Stdout) {
		if err := ipc.Send(conn, ipc.Frame{Type: "stdout", Data: chunk}); err != nil {
			return
		}
	}
	for _, chunk := range execOutputChunks(result.Stderr) {
		if err := ipc.Send(conn, ipc.Frame{Type: "stderr", Data: chunk}); err != nil {
			return
		}
	}
	ipc.Send(conn, ipc.Frame{Type: "exit", Code: result.ExitCode})
}

func (dc *daemonContext) handleStatus(conn net.Conn) {
	stats := dc.pool.Stats()
	conns := make([]ipc.ConnInfo, len(stats))
	for i, s := range stats {
		conns[i] = ipc.ConnInfo{
			Key:       s.Key,
			Alias:     s.Alias,
			Host:      s.Host,
			Port:      s.Port,
			IdleSince: s.IdleSince.Unix(),
		}
	}
	resp := ipc.StatusResponse{
		Running:     true,
		Uptime:      int64(time.Since(dc.startTime).Seconds()),
		Connections: conns,
	}
	ipc.Send(conn, resp)
}

// prewarmCredentialPassphrase forces one credential-store decryption while the
// daemon still runs in the foreground (where a TTY or SSHQ_CREDENTIAL_PASSPHRASE
// may be available), so a passphrase-mode store is unlocked and cached before
// the background accept loop — which has no TTY — needs it. A key-mode store
// decrypts without ever invoking the passphrase callback, so this is a no-op for
// it. Failures only warn: real credential errors are surfaced per-operation
// (see hostToConnConfigWithCredentials) rather than blocking daemon startup.
func prewarmCredentialPassphrase(w *output.Writer, creds *credential.Store) {
	if creds == nil {
		return
	}
	if _, err := creds.List(); err != nil {
		if errors.Is(err, credential.ErrNotFound) {
			return
		}
		w.Info("warning: credential store not unlocked: " + err.Error())
	}
}

func writePID() error {
	return os.WriteFile(ipc.PIDPath(), []byte(strconv.Itoa(os.Getpid())), 0600)
}

func removePID() {
	os.Remove(ipc.PIDPath())
}
