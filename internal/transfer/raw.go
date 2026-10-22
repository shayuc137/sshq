package transfer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/shayuc137/sshq/internal/sshclient"
	"golang.org/x/crypto/ssh"
)

type rawEngine struct {
	client *sshclient.Client
	mkdirs bool
}

func newRawEngine(client *sshclient.Client, opts ...engineOptions) *rawEngine {
	e := &rawEngine{client: client}
	if len(opts) > 0 {
		e.mkdirs = opts[0].mkdirs
	}
	return e
}

func (e *rawEngine) Name() string { return "raw" }
func (e *rawEngine) Close() error { return nil }

func (e *rawEngine) Upload(ctx context.Context, localPath, remotePath string, progress ProgressFunc) (*Result, error) {
	target, err := e.ResolveDestination(ctx, remotePath, filepath.Base(localPath))
	if err != nil {
		return nil, err
	}
	return e.uploadFile(ctx, localPath, target, progress)
}

func (e *rawEngine) uploadFile(ctx context.Context, localPath, remotePath string, progress ProgressFunc) (*Result, error) {
	start := time.Now()

	local, err := os.Open(localPath)
	if err != nil {
		return nil, fmt.Errorf("open local file: %w", err)
	}
	defer local.Close()

	stat, err := local.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat local file: %w", err)
	}
	if stat.IsDir() {
		return nil, fmt.Errorf("%q is a directory, use --recursive", localPath)
	}

	tmpPath := remotePath + ".sshq.tmp"
	remoteDir := path.Dir(remotePath)
	if err := e.prepareRemoteParent(remoteDir); err != nil {
		return nil, err
	}

	session, err := e.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("stdin pipe: %w", err)
	}

	cmd := rawWriteCommand(remoteDir, tmpPath, e.mkdirs)
	if err := session.Start(cmd); err != nil {
		session.Close()
		return nil, fmt.Errorf("start remote write: %w", err)
	}

	tracker := NewProgressTracker(filepath.Base(remotePath), stat.Size(), progress)
	written, copyErr := copyWithProgress(ctx, stdin, local, tracker)
	stdin.Close()
	waitErr := session.Wait()

	if copyErr != nil || ctx.Err() != nil {
		e.remoteCleanup(tmpPath)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, copyErr
	}
	if waitErr != nil {
		e.remoteCleanup(tmpPath)
		return nil, fmt.Errorf("remote write: %w", waitErr)
	}

	if err := e.remoteRename(tmpPath, remotePath); err != nil {
		e.remoteCleanup(tmpPath)
		return nil, fmt.Errorf("rename temp file: %w", err)
	}

	tracker.Finish()
	return &Result{
		Direction: "upload",
		Remote:    remotePath,
		Local:     localPath,
		Size:      written,
		Duration:  formatDuration(time.Since(start)),
		Engine:    e.Name(),
		Files:     1,
	}, nil
}

func (e *rawEngine) Download(ctx context.Context, remotePath, localPath string, progress ProgressFunc) (*Result, error) {
	target, err := resolveLocalTarget(localPath, path.Base(remotePath), false)
	if err != nil {
		return nil, err
	}
	return e.downloadFile(ctx, remotePath, target, progress)
}

func (e *rawEngine) downloadFile(ctx context.Context, remotePath, localPath string, progress ProgressFunc) (*Result, error) {
	start := time.Now()

	size, err := e.remoteFileSize(remotePath)
	if err != nil {
		return nil, fmt.Errorf("remote file not found: %s", remotePath)
	}

	tmpPath := localPath + ".sshq.tmp"

	if dir := filepath.Dir(localPath); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}

	session, err := e.client.NewSession()
	if err != nil {
		return nil, fmt.Errorf("create session: %w", err)
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("stdout pipe: %w", err)
	}

	cmd := fmt.Sprintf("cat '%s'", shellEscape(remotePath))
	if err := session.Start(cmd); err != nil {
		session.Close()
		return nil, fmt.Errorf("start remote read: %w", err)
	}

	local, err := os.Create(tmpPath)
	if err != nil {
		session.Close()
		return nil, fmt.Errorf("create local file: %w", err)
	}

	tracker := NewProgressTracker(filepath.Base(localPath), size, progress)
	written, copyErr := copyWithProgress(ctx, local, stdout, tracker)
	local.Close()
	waitErr := session.Wait()

	if copyErr != nil || ctx.Err() != nil {
		os.Remove(tmpPath)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, copyErr
	}
	if waitErr != nil {
		os.Remove(tmpPath)
		return nil, fmt.Errorf("remote read: %w", waitErr)
	}

	if err := os.Rename(tmpPath, localPath); err != nil {
		os.Remove(tmpPath)
		return nil, fmt.Errorf("rename temp file: %w", err)
	}

	tracker.Finish()
	return &Result{
		Direction: "download",
		Remote:    remotePath,
		Local:     localPath,
		Size:      written,
		Duration:  formatDuration(time.Since(start)),
		Engine:    e.Name(),
		Files:     1,
	}, nil
}

func (e *rawEngine) UploadRecursive(ctx context.Context, localDir, remoteDir string, progress ProgressFunc) (*Result, error) {
	start := time.Now()
	name, err := copyName(filepath.Base(localDir))
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(localDir)
	if err != nil {
		return nil, fmt.Errorf("stat local source: %w", err)
	}
	if !info.IsDir() {
		return e.Upload(ctx, localDir, remoteDir, progress)
	}
	root, err := e.PrepareRecursiveDestination(ctx, remoteDir, name)
	if err != nil {
		return nil, err
	}
	var totalSize int64
	var totalFiles int
	err = filepath.Walk(localDir, func(localPath string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(localDir, localPath)
		if err != nil {
			return err
		}
		remotePath := path.Join(root, filepath.ToSlash(rel))
		if info.IsDir() {
			return e.remoteMkdirAll(remotePath)
		}
		r, err := e.uploadFile(ctx, localPath, remotePath, progress)
		if err != nil {
			return fmt.Errorf("upload %s: %w", rel, err)
		}
		totalSize += r.Size
		totalFiles++
		return nil
	})
	if err != nil {
		return nil, err
	}
	return &Result{
		Direction: "upload",
		Remote:    root,
		Local:     localDir,
		Size:      totalSize,
		Duration:  formatDuration(time.Since(start)),
		Engine:    e.Name(),
		Files:     totalFiles,
	}, nil
}

func (e *rawEngine) DownloadRecursive(ctx context.Context, remoteDir, localDir string, progress ProgressFunc) (*Result, error) {
	start := time.Now()

	name, err := copyName(path.Base(remoteDir))
	if err != nil {
		return nil, err
	}
	kind, err := e.Stat(ctx, remoteDir)
	if err != nil {
		return nil, err
	}
	if kind == PathMissing {
		return nil, fmt.Errorf("remote source %s: %w", remoteDir, os.ErrNotExist)
	}
	if kind == PathFile {
		return e.Download(ctx, remoteDir, localDir, progress)
	}
	root, err := resolveLocalTarget(localDir, name, true)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(root, 0755); err != nil {
		return nil, err
	}
	var totalSize int64
	var totalFiles int

	files, err := e.ListFiles(ctx, remoteDir)
	if err != nil {
		return nil, fmt.Errorf("list remote directory: %w", err)
	}
	for _, rel := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		remotePath := path.Join(remoteDir, rel)
		localPath := filepath.Join(root, filepath.FromSlash(rel))

		r, err := e.downloadFile(ctx, remotePath, localPath, progress)
		if err != nil {
			return nil, fmt.Errorf("download %s: %w", rel, err)
		}
		totalSize += r.Size
		totalFiles++
	}
	return &Result{
		Direction: "download",
		Remote:    remoteDir,
		Local:     root,
		Size:      totalSize,
		Duration:  formatDuration(time.Since(start)),
		Engine:    e.Name(),
		Files:     totalFiles,
	}, nil
}

func (e *rawEngine) ResolveDestination(ctx context.Context, remoteDst, name string) (string, error) {
	return resolveRemoteTarget(ctx, remoteDst, name, false, e.Stat)
}

func (e *rawEngine) PrepareRecursiveDestination(ctx context.Context, remoteDst, name string) (string, error) {
	root, err := resolveRemoteTarget(ctx, remoteDst, name, true, e.Stat)
	if err != nil {
		return "", err
	}
	root = path.Clean(root)
	if err := e.prepareRemoteParent(path.Dir(root)); err != nil {
		return "", err
	}
	if err := e.remoteMkdirAll(root); err != nil {
		return "", fmt.Errorf("create remote destination directory %s: %w", root, err)
	}
	// Once the requested root is admitted, directories beneath it are part of
	// the recursive copy rather than user-requested parent creation.
	e.mkdirs = true
	return root, nil
}

func (e *rawEngine) OpenRead(_ context.Context, remotePath string) (io.ReadCloser, int64, error) {
	size, _ := e.remoteFileSize(remotePath)

	session, err := e.client.NewSession()
	if err != nil {
		return nil, 0, err
	}

	stdout, err := session.StdoutPipe()
	if err != nil {
		session.Close()
		return nil, 0, err
	}

	cmd := fmt.Sprintf("cat '%s'", shellEscape(remotePath))
	if err := session.Start(cmd); err != nil {
		session.Close()
		return nil, 0, err
	}

	return &sessionReader{session: session, reader: stdout}, size, nil
}

func (e *rawEngine) OpenWrite(_ context.Context, remotePath string) (io.WriteCloser, func() error, func(), error) {
	tmpPath := remotePath + ".sshq.tmp"
	remoteDir := path.Dir(remotePath)
	if err := e.prepareRemoteParent(remoteDir); err != nil {
		return nil, nil, nil, err
	}

	session, err := e.client.NewSession()
	if err != nil {
		return nil, nil, nil, err
	}

	stdin, err := session.StdinPipe()
	if err != nil {
		session.Close()
		return nil, nil, nil, err
	}

	cmd := rawWriteCommand(remoteDir, tmpPath, e.mkdirs)
	if err := session.Start(cmd); err != nil {
		session.Close()
		return nil, nil, nil, err
	}

	writer := &sessionWriter{session: session, writer: stdin}
	commit := func() error {
		stdin.Close()
		if err := session.Wait(); err != nil {
			e.remoteCleanup(tmpPath)
			return err
		}
		return e.remoteRename(tmpPath, remotePath)
	}
	rollback := func() {
		stdin.Close()
		session.Wait()
		e.remoteCleanup(tmpPath)
	}

	return writer, commit, rollback, nil
}

// rawDestIsDirExit tags the guard in remoteRename. mv -f onto a directory
// moves the temp file inside it and exits 0, so the copy would report success
// while the file sits at dst/<name>.sshq.tmp.
const rawDestIsDirExit = 3

func (e *rawEngine) remoteRename(src, dst string) error {
	session, err := e.client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	err = session.Run(fmt.Sprintf("if [ -d '%[2]s' ]; then exit %[3]d; fi; mv -f '%[1]s' '%[2]s'", shellEscape(src), shellEscape(dst), rawDestIsDirExit))
	var exitErr *ssh.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitStatus() == rawDestIsDirExit {
		return fmt.Errorf("%w: %s", ErrDestinationIsDir, dst)
	}
	return err
}

func (e *rawEngine) prepareRemoteParent(remoteDir string) error {
	if remoteDir == "." || remoteDir == "/" {
		return nil
	}
	session, err := e.client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	if e.mkdirs {
		if err := session.Run(fmt.Sprintf("mkdir -p '%s'", shellEscape(remoteDir))); err != nil {
			return fmt.Errorf("create remote parent directory %s: %w", remoteDir, err)
		}
		return nil
	}
	if err := session.Run(fmt.Sprintf("test -d '%s'", shellEscape(remoteDir))); err != nil {
		return &RemoteParentMissingError{Path: remoteDir}
	}
	return nil
}

func (e *rawEngine) remoteMkdirAll(remoteDir string) error {
	if remoteDir == "." || remoteDir == "/" {
		return nil
	}
	session, err := e.client.NewSession()
	if err != nil {
		return err
	}
	defer session.Close()
	return session.Run(fmt.Sprintf("mkdir -p '%s'", shellEscape(remoteDir)))
}

func rawWriteCommand(remoteDir, tmpPath string, mkdirs bool) string {
	write := fmt.Sprintf("cat > '%s'", shellEscape(tmpPath))
	if !mkdirs || remoteDir == "." || remoteDir == "/" {
		return write
	}
	return fmt.Sprintf("mkdir -p '%s' && %s", shellEscape(remoteDir), write)
}

func (e *rawEngine) remoteCleanup(path string) {
	session, err := e.client.NewSession()
	if err != nil {
		return
	}
	defer session.Close()
	session.Run(fmt.Sprintf("rm -f '%s'", shellEscape(path)))
}

func (e *rawEngine) remoteFileSize(path string) (int64, error) {
	session, err := e.client.NewSession()
	if err != nil {
		return 0, err
	}
	defer session.Close()

	out, err := session.Output(fmt.Sprintf("stat -c %%s '%s' 2>/dev/null || wc -c < '%s'", shellEscape(path), shellEscape(path)))
	if err != nil {
		return 0, err
	}

	var size int64
	fmt.Sscanf(strings.TrimSpace(string(out)), "%d", &size)
	return size, nil
}

func (e *rawEngine) remoteListFiles(dir string) ([]string, error) {
	session, err := e.client.NewSession()
	if err != nil {
		return nil, err
	}
	defer session.Close()

	out, err := session.Output(fmt.Sprintf("find '%s' -type f 2>/dev/null", shellEscape(dir)))
	if err != nil {
		return nil, err
	}

	var files []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if line != "" {
			files = append(files, line)
		}
	}
	return files, nil
}

func shellEscape(s string) string {
	return strings.ReplaceAll(s, "'", "'\\''")
}

type sessionReader struct {
	session *ssh.Session
	reader  io.Reader
}

func (r *sessionReader) Read(p []byte) (int, error) { return r.reader.Read(p) }
func (r *sessionReader) Close() error {
	r.session.Close()
	return nil
}

type sessionWriter struct {
	session *ssh.Session
	writer  io.WriteCloser
}

func (w *sessionWriter) Write(p []byte) (int, error) { return w.writer.Write(p) }
func (w *sessionWriter) Close() error {
	return w.writer.Close()
}

func (e *rawEngine) Stat(ctx context.Context, remotePath string) (PathKind, error) {
	if err := ctx.Err(); err != nil {
		return PathMissing, err
	}
	session, err := e.client.NewSession()
	if err != nil {
		return PathMissing, err
	}
	defer session.Close()
	stop := context.AfterFunc(ctx, func() { session.Close() })
	defer stop()
	quoted := shellEscape(trimRemoteSeparators(remotePath))
	out, err := session.Output(fmt.Sprintf("if [ -d '%s' ]; then printf dir; elif [ -e '%s' ]; then printf file; else printf missing; fi", quoted, quoted))
	if err != nil {
		return PathMissing, fmt.Errorf("stat remote path %s: %w", remotePath, err)
	}
	switch strings.TrimSpace(string(out)) {
	case "dir":
		return PathDir, nil
	case "file":
		return PathFile, nil
	case "missing":
		return PathMissing, nil
	default:
		return PathMissing, fmt.Errorf("unexpected remote stat response: %q", out)
	}
}

func (e *rawEngine) ListFiles(ctx context.Context, remoteDir string) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	paths, err := e.remoteListFiles(remoteDir)
	if err != nil {
		return nil, err
	}
	files := make([]string, 0, len(paths))
	for _, p := range paths {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		rel, ok := relUnder(remoteDir, p)
		if !ok {
			return nil, fmt.Errorf("remote path %q is outside source %q", p, remoteDir)
		}
		files = append(files, rel)
	}
	return files, nil
}
