package transfer

import (
	"context"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"time"

	"github.com/pkg/sftp"
	"github.com/shayuc137/sshq/internal/sshclient"
)

const chunkSize = 32 * 1024

type sftpEngine struct {
	client  *sftp.Client
	mkdirs  bool
	windows bool
}

func newSFTPEngine(sshClient *sshclient.Client, opts engineOptions) (*sftpEngine, error) {
	c, err := sftp.NewClient(sshClient.Client)
	if err != nil {
		return nil, err
	}
	return &sftpEngine{client: c, mkdirs: opts.mkdirs, windows: opts.windows}, nil
}

func (e *sftpEngine) Name() string { return "sftp" }

func (e *sftpEngine) Close() error {
	return e.client.Close()
}

func (e *sftpEngine) Upload(ctx context.Context, localPath, remotePath string, progress ProgressFunc) (*Result, error) {
	target, err := e.ResolveDestination(ctx, remotePath, filepath.Base(localPath))
	if err != nil {
		return nil, err
	}
	return e.uploadFile(ctx, localPath, target, progress)
}

func (e *sftpEngine) uploadFile(ctx context.Context, localPath, remotePath string, progress ProgressFunc) (*Result, error) {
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

	if err := e.prepareRemoteParent(remotePath); err != nil {
		return nil, err
	}

	remote, err := e.client.Create(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("create remote file: %w", err)
	}

	tracker := NewProgressTracker(path.Base(remotePath), stat.Size(), progress)
	written, err := copyWithProgress(ctx, remote, local, tracker)
	remote.Close()

	if err != nil {
		e.client.Remove(tmpPath)
		return nil, err
	}

	if err := e.atomicRename(tmpPath, remotePath); err != nil {
		e.client.Remove(tmpPath)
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

func (e *sftpEngine) Download(ctx context.Context, remotePath, localPath string, progress ProgressFunc) (*Result, error) {
	remotePath = e.normalizeRemotePath(remotePath)
	target, err := resolveLocalTarget(localPath, path.Base(remotePath), false)
	if err != nil {
		return nil, err
	}
	return e.downloadFile(ctx, remotePath, target, progress)
}

func (e *sftpEngine) downloadFile(ctx context.Context, remotePath, localPath string, progress ProgressFunc) (*Result, error) {
	start := time.Now()
	remotePath = e.normalizeRemotePath(remotePath)

	remote, err := e.client.Open(remotePath)
	if err != nil {
		return nil, fmt.Errorf("open remote file: %w", err)
	}
	defer remote.Close()

	stat, err := remote.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat remote file: %w", err)
	}
	if stat.IsDir() {
		return nil, fmt.Errorf("%q is a directory, use --recursive", remotePath)
	}

	tmpPath := localPath + ".sshq.tmp"

	if dir := filepath.Dir(localPath); dir != "." {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}

	local, err := os.Create(tmpPath)
	if err != nil {
		return nil, fmt.Errorf("create local file: %w", err)
	}

	tracker := NewProgressTracker(stat.Name(), stat.Size(), progress)
	written, err := copyWithProgress(ctx, local, remote, tracker)
	local.Close()

	if err != nil {
		os.Remove(tmpPath)
		return nil, err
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

func (e *sftpEngine) UploadRecursive(ctx context.Context, localDir, remoteDir string, progress ProgressFunc) (*Result, error) {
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
			return e.client.MkdirAll(remotePath)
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

func (e *sftpEngine) DownloadRecursive(ctx context.Context, remoteDir, localDir string, progress ProgressFunc) (*Result, error) {
	start := time.Now()
	remoteDir = e.normalizeRemotePath(remoteDir)
	name, err := remoteCopyName(remoteDir, e.windows)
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

	walker := e.client.Walk(remoteDir)
	for walker.Step() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := walker.Err(); err != nil {
			return nil, err
		}
		remotePath := walker.Path()
		rel, ok := relUnder(remoteDir, remotePath)
		if !ok {
			return nil, fmt.Errorf("remote path %q is outside source %q", remotePath, remoteDir)
		}
		localPath := filepath.Join(root, filepath.FromSlash(rel))
		if walker.Stat().IsDir() {
			if err := os.MkdirAll(localPath, 0755); err != nil {
				return nil, err
			}
			continue
		}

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

func (e *sftpEngine) ResolveDestination(ctx context.Context, remoteDst, name string) (string, error) {
	return resolveRemoteTarget(ctx, e.normalizeRemotePath(remoteDst), name, false, e.Stat)
}

func (e *sftpEngine) PrepareRecursiveDestination(ctx context.Context, remoteDst, name string) (string, error) {
	root, err := resolveRemoteTarget(ctx, e.normalizeRemotePath(remoteDst), name, true, e.Stat)
	if err != nil {
		return "", err
	}
	root = cleanRemoteDestination(root, e.windows)
	if !isRemoteRoot(root, e.windows) {
		if err := e.prepareRemoteParent(root); err != nil {
			return "", err
		}
	}
	if err := e.client.MkdirAll(root); err != nil {
		return "", fmt.Errorf("create remote destination directory %s: %w", root, err)
	}
	// Once the requested root is admitted, directories beneath it are part of
	// the recursive copy rather than user-requested parent creation.
	e.mkdirs = true
	return root, nil
}

func (e *sftpEngine) OpenRead(_ context.Context, remotePath string) (io.ReadCloser, int64, error) {
	remotePath = e.normalizeRemotePath(remotePath)
	f, err := e.client.Open(remotePath)
	if err != nil {
		return nil, 0, err
	}
	stat, err := f.Stat()
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, stat.Size(), nil
}

func (e *sftpEngine) OpenWrite(_ context.Context, remotePath string) (io.WriteCloser, func() error, func(), error) {
	remotePath = e.normalizeRemotePath(remotePath)
	if err := e.prepareRemoteParent(remotePath); err != nil {
		return nil, nil, nil, err
	}

	tmpPath := remotePath + ".sshq.tmp"
	f, err := e.client.Create(tmpPath)
	if err != nil {
		return nil, nil, nil, err
	}

	commit := func() error {
		return e.atomicRename(tmpPath, remotePath)
	}
	rollback := func() {
		e.client.Remove(tmpPath)
	}

	return f, commit, rollback, nil
}

func copyWithProgress(ctx context.Context, dst io.Writer, src io.Reader, tracker *ProgressTracker) (int64, error) {
	buf := make([]byte, chunkSize)
	var written int64

	for {
		if ctx.Err() != nil {
			return written, ctx.Err()
		}

		n, err := src.Read(buf)
		if n > 0 {
			nw, ew := dst.Write(buf[:n])
			if nw > 0 {
				written += int64(nw)
				if tracker != nil {
					tracker.Update(nw)
				}
			}
			if ew != nil {
				return written, ew
			}
		}
		if err == io.EOF {
			return written, nil
		}
		if err != nil {
			return written, err
		}
	}
}

func (e *sftpEngine) atomicRename(src, dst string) error {
	if err := e.client.PosixRename(src, dst); err == nil {
		return nil
	}
	// Remove deletes empty directories too, so without this check an empty
	// directory at dst would be silently replaced by the file.
	if info, err := e.client.Stat(dst); err == nil && info.IsDir() {
		return fmt.Errorf("%w: %s", ErrDestinationIsDir, dst)
	}
	e.client.Remove(dst)
	return e.client.Rename(src, dst)
}

func (e *sftpEngine) normalizeRemotePath(remotePath string) string {
	return normalizeRemotePath(remotePath, e.windows)
}

func (e *sftpEngine) Stat(ctx context.Context, remotePath string) (PathKind, error) {
	if err := ctx.Err(); err != nil {
		return PathMissing, err
	}
	remotePath = remoteStatPath(e.normalizeRemotePath(remotePath), e.windows)
	info, err := e.client.Stat(remotePath)
	if os.IsNotExist(err) {
		return PathMissing, nil
	}
	if err != nil {
		return PathMissing, fmt.Errorf("stat remote path %s: %w", remotePath, err)
	}
	if info.IsDir() {
		return PathDir, nil
	}
	return PathFile, nil
}

func (e *sftpEngine) ListFiles(ctx context.Context, remoteDir string) ([]string, error) {
	remoteDir = e.normalizeRemotePath(remoteDir)
	var files []string
	walker := e.client.Walk(remoteDir)
	for walker.Step() {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := walker.Err(); err != nil {
			return nil, err
		}
		if walker.Stat().IsDir() {
			continue
		}
		rel, ok := relUnder(remoteDir, walker.Path())
		if !ok {
			return nil, fmt.Errorf("remote path %q is outside source %q", walker.Path(), remoteDir)
		}
		files = append(files, rel)
	}
	return files, nil
}

func (e *sftpEngine) prepareRemoteParent(remotePath string) error {
	return prepareSFTPRemoteParent(remotePath, e.mkdirs, e.client.Stat, e.client.MkdirAll)
}

func prepareSFTPRemoteParent(remotePath string, mkdirs bool, stat func(string) (os.FileInfo, error), mkdirAll func(string) error) error {
	remoteDir := path.Dir(remotePath)
	if remoteDir == "." || remoteDir == "/" {
		return nil
	}
	if mkdirs {
		if err := mkdirAll(remoteDir); err != nil {
			return fmt.Errorf("create remote parent directory %s: %w", remoteDir, err)
		}
		return nil
	}
	info, err := stat(remoteDir)
	if err != nil {
		if os.IsNotExist(err) {
			return &RemoteParentMissingError{Path: remoteDir}
		}
		return fmt.Errorf("stat remote parent directory %s: %w", remoteDir, err)
	}
	if !info.IsDir() {
		return &RemoteParentMissingError{Path: remoteDir}
	}
	return nil
}
