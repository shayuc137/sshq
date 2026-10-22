package transfer

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/shayuc137/sshq/internal/humanize"
	"github.com/shayuc137/sshq/internal/remote"
	"github.com/shayuc137/sshq/internal/sshclient"
)

type Result struct {
	Direction string `json:"direction"`
	Remote    string `json:"remote"`
	Local     string `json:"local,omitempty"`
	Size      int64  `json:"size"`
	Duration  string `json:"duration"`
	Engine    string `json:"engine"`
	Files     int    `json:"files"`
}

// Pretty renders a transfer result summary for output.Writer.Render in non-JSON mode.
func (r *Result) Pretty() string {
	target := r.Remote
	if r.Direction == "download" && r.Local != "" {
		target = r.Local
	}
	if r.Files > 1 {
		return fmt.Sprintf("%s %d files %s %s %s",
			target, r.Files, humanize.Bytes(r.Size), r.Duration, r.Engine)
	}
	return fmt.Sprintf("%s %s %s %s",
		target, humanize.Bytes(r.Size), r.Duration, r.Engine)
}

type Engine interface {
	Upload(ctx context.Context, localPath, remotePath string, progress ProgressFunc) (*Result, error)
	Download(ctx context.Context, remotePath, localPath string, progress ProgressFunc) (*Result, error)
	UploadRecursive(ctx context.Context, localDir, remoteDir string, progress ProgressFunc) (*Result, error)
	DownloadRecursive(ctx context.Context, remoteDir, localDir string, progress ProgressFunc) (*Result, error)
	Stat(ctx context.Context, remotePath string) (PathKind, error)
	ResolveDestination(ctx context.Context, remoteDst, name string) (string, error)
	PrepareRecursiveDestination(ctx context.Context, remoteDst, name string) (string, error)
	ListFiles(ctx context.Context, remoteDir string) ([]string, error)
	OpenRead(ctx context.Context, remotePath string) (io.ReadCloser, int64, error)
	OpenWrite(ctx context.Context, remotePath string) (io.WriteCloser, func() error, func(), error)
	Close() error
	Name() string
}

type EngineOption func(*engineOptions)

type engineOptions struct {
	mkdirs  bool
	windows bool
}

func WithMkdirs() EngineOption {
	return func(opts *engineOptions) { opts.mkdirs = true }
}

func NewEngine(client *sshclient.Client, profile *remote.Profile, info func(string), options ...EngineOption) (Engine, error) {
	opts := engineOptions{windows: isWindows(profile)}
	for _, option := range options {
		option(&opts)
	}

	eng, err := newSFTPEngine(client, opts)
	if err == nil {
		return eng, nil
	}
	if isWindows(profile) && profile.NeedsStdinInjection() {
		return nil, fmt.Errorf("SFTP required on Windows — raw stream fallback not available; enable sftp-server on the remote host")
	}
	if info != nil {
		info("sftp unavailable, using raw stream")
	}
	return newRawEngine(client, opts), nil
}

func formatDuration(d time.Duration) string {
	if d < time.Second {
		return fmt.Sprintf("%dms", d.Milliseconds())
	}
	return fmt.Sprintf("%.1fs", d.Seconds())
}
