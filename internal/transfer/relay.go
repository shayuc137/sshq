package transfer

import (
	"context"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/shayuc137/sshq/internal/remote"
	"github.com/shayuc137/sshq/internal/sshclient"
)

func RunRelay(ctx context.Context, srcClient, dstClient *sshclient.Client, srcPath, dstPath string, srcProfile, dstProfile *remote.Profile, info func(string), progress ProgressFunc, options ...EngineOption) (*Result, error) {
	return runRelay(ctx, srcClient, dstClient, srcPath, dstPath, srcProfile, dstProfile, info, progress, false, options...)
}

func RunRelayRecursive(ctx context.Context, srcClient, dstClient *sshclient.Client, srcPath, dstPath string, srcProfile, dstProfile *remote.Profile, info func(string), progress ProgressFunc, options ...EngineOption) (*Result, error) {
	return runRelay(ctx, srcClient, dstClient, srcPath, dstPath, srcProfile, dstProfile, info, progress, true, options...)
}

func runRelay(ctx context.Context, srcClient, dstClient *sshclient.Client, srcPath, dstPath string, srcProfile, dstProfile *remote.Profile, info func(string), progress ProgressFunc, recursive bool, options ...EngineOption) (*Result, error) {
	srcPath = normalizeRemotePath(srcPath, isWindows(srcProfile))
	if recursive {
		if err := ValidateRecursiveSource(srcPath); err != nil {
			return nil, err
		}
	}
	srcEngine, err := NewEngine(srcClient, srcProfile, func(msg string) {
		if info != nil {
			info("source: " + msg)
		}
	})
	if err != nil {
		return nil, fmt.Errorf("source engine: %w", err)
	}
	defer srcEngine.Close()
	dstEngine, err := NewEngine(dstClient, dstProfile, func(msg string) {
		if info != nil {
			info("destination: " + msg)
		}
	}, options...)
	if err != nil {
		return nil, fmt.Errorf("destination engine: %w", err)
	}
	defer dstEngine.Close()
	return relayWithEngines(ctx, srcEngine, dstEngine, srcPath, dstPath, recursive, progress, isWindows(srcProfile))
}

func relayWithEngines(ctx context.Context, src, dst Engine, srcPath, dstPath string, recursive bool, progress ProgressFunc, srcWindows bool) (*Result, error) {
	start := time.Now()
	if recursive {
		kind, err := src.Stat(ctx, srcPath)
		if err != nil {
			return nil, err
		}
		if kind == PathMissing {
			return nil, fmt.Errorf("remote source %s: %w", srcPath, os.ErrNotExist)
		}
		recursive = kind == PathDir
	}
	result := &Result{Direction: "relay", Engine: src.Name() + "→" + dst.Name()}
	if recursive {
		name, err := remoteCopyName(srcPath, srcWindows)
		if err != nil {
			return nil, err
		}
		root, err := dst.PrepareRecursiveDestination(ctx, dstPath, name)
		if err != nil {
			return nil, fmt.Errorf("prepare destination: %w", err)
		}
		files, err := src.ListFiles(ctx, srcPath)
		if err != nil {
			return nil, fmt.Errorf("list source directory: %w", err)
		}
		for _, rel := range files {
			written, err := relayFile(ctx, src, dst, path.Join(srcPath, rel), path.Join(root, rel), progress)
			if err != nil {
				return nil, fmt.Errorf("relay %s: %w", rel, err)
			}
			result.Size += written
			result.Files++
		}
		result.Remote = root
	} else {
		target, err := dst.ResolveDestination(ctx, dstPath, path.Base(srcPath))
		if err != nil {
			return nil, err
		}
		written, err := relayFile(ctx, src, dst, srcPath, target, progress)
		if err != nil {
			return nil, err
		}
		result.Remote, result.Size, result.Files = target, written, 1
	}
	result.Duration = formatDuration(time.Since(start))
	return result, nil
}

func relayFile(ctx context.Context, src, dst Engine, srcPath, dstPath string, progress ProgressFunc) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	reader, size, err := src.OpenRead(ctx, srcPath)
	if err != nil {
		return 0, fmt.Errorf("open source: %w", err)
	}
	defer reader.Close()
	writer, commit, rollback, err := dst.OpenWrite(ctx, dstPath)
	if err != nil {
		return 0, fmt.Errorf("open destination: %w", err)
	}
	tracker := NewProgressTracker(path.Base(srcPath), size, progress)
	written, copyErr := copyWithProgress(ctx, writer, reader, tracker)
	closeErr := writer.Close()
	if err := ctx.Err(); err != nil {
		rollback()
		return written, err
	}
	if copyErr != nil {
		rollback()
		return written, copyErr
	}
	if closeErr != nil {
		rollback()
		return written, closeErr
	}
	if err := commit(); err != nil {
		rollback()
		return written, fmt.Errorf("commit destination: %w", err)
	}
	tracker.Finish()
	return written, nil
}
