package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/shayuc137/sshq/internal/remote"
)

// Every cp destination, single-file or recursive, in every direction and
// engine, resolves through resolveTarget. The rule used to live in six
// places that drifted apart, which is how `cp -r` ended up pouring a
// directory's contents into the destination instead of creating it there.
//
// Security invariant: copyName yields either "" or a single path element
// that is not "..", so a resolved target is always dst or dst/name. Policy
// checks therefore keep applying to the dst the user asked for, before any
// connection is made; do not let resolution produce anything outside it.

type PathKind int

const (
	PathMissing PathKind = iota
	PathDir
	PathFile // exists and is not a directory
)

var ErrParentSource = errors.New("recursive source must not end in '..'")

// ErrDestinationIsDir mirrors cp's "cannot overwrite directory with
// non-directory". The commit step must check for it explicitly: the SFTP
// rename fallback removes the target first, which deletes an empty
// directory, and raw `mv -f` moves the temp file inside a directory and
// still exits 0.
var ErrDestinationIsDir = errors.New("cannot overwrite a directory with a file")

type DestinationNotDirError struct{ Path string }

func (e *DestinationNotDirError) Error() string {
	return fmt.Sprintf("destination is not a directory: %s", e.Path)
}

// copyName returns the entry a recursive copy creates under a directory
// destination. "" selects contents mode, as with GNU cp's `src/.`.
func copyName(base string) (string, error) {
	switch base {
	case ".", "/", `\`:
		return "", nil
	case "..":
		return "", ErrParentSource
	default:
		return base, nil
	}
}

// resolveTarget follows cp/scp: a destination that names a directory, by a
// trailing separator or by already being one, receives src's name; any
// other destination is the new name itself.
//
// One deliberate departure: a trailing separator means "inside dst" even
// when dst is missing, leaving the missing parent to the --mkdirs check
// rather than creating dst as the copy. Agents retry after timeouts, and
// this keeps `dst/` idempotent, where cp's rule would nest dst/name on
// the second run.
func resolveTarget(dst, name string, trailingSep bool, kind PathKind, recursive bool, join func(...string) string) (string, error) {
	if kind == PathFile && (trailingSep || recursive) {
		return "", &DestinationNotDirError{Path: dst}
	}
	if name != "" && (trailingSep || kind == PathDir) {
		return join(dst, name), nil
	}
	return dst, nil
}

// relUnder replaces string slicing on remote listings, which broke whenever
// root carried a trailing "/" or BusyBox find printed "//".
func relUnder(root, p string) (string, bool) {
	root, p = path.Clean(root), path.Clean(p)
	if root == p {
		return ".", true
	}
	if root == "." {
		if path.IsAbs(p) || p == ".." || strings.HasPrefix(p, "../") {
			return "", false
		}
		return p, true
	}
	prefix := strings.TrimRight(root, "/") + "/"
	rel, ok := strings.CutPrefix(p, prefix)
	if !ok {
		return "", false
	}
	return rel, true
}

// ValidateRecursiveSource lets the CLI reject a ".." source before it
// connects. Both separators count because the remote OS is not known yet.
func ValidateRecursiveSource(p string) error {
	_, err := copyName(path.Base(strings.ReplaceAll(p, `\`, "/")))
	return err
}

func trimLocalSeparators(p string) string {
	trimmed := strings.TrimRightFunc(p, func(r rune) bool { return r < 256 && os.IsPathSeparator(uint8(r)) })
	if trimmed == "" || trimmed == filepath.VolumeName(p) {
		return p
	}
	return trimmed
}

func resolveLocalTarget(dst, name string, recursive bool) (string, error) {
	kind := PathMissing
	info, err := os.Stat(trimLocalSeparators(dst))
	if err == nil {
		kind = PathFile
		if info.IsDir() {
			kind = PathDir
		}
	} else if !os.IsNotExist(err) {
		return "", fmt.Errorf("stat local destination %s: %w", dst, err)
	}
	trailing := len(dst) > 0 && os.IsPathSeparator(dst[len(dst)-1])
	return resolveTarget(dst, name, trailing, kind, recursive, filepath.Join)
}

func hasRemoteTrailingSeparator(p string) bool { return strings.HasSuffix(p, "/") }

func trimRemoteSeparators(p string) string {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" && p != "" {
		return "/"
	}
	return trimmed
}

func normalizeRemotePath(p string, windows bool) string {
	if windows {
		return strings.ReplaceAll(p, `\`, "/")
	}
	return p
}

func isWindows(profile *remote.Profile) bool { return profile != nil && profile.IsWindows() }

func resolveRemoteTarget(ctx context.Context, dst, name string, recursive bool, stat func(context.Context, string) (PathKind, error)) (string, error) {
	kind, err := stat(ctx, dst)
	if err != nil {
		return "", err
	}
	return resolveTarget(dst, name, hasRemoteTrailingSeparator(dst), kind, recursive, path.Join)
}

// Windows drive/share roots must not become basenames or drive-relative paths.
func isRemoteRoot(p string, windows bool) bool {
	trimmed := strings.TrimRight(p, "/")
	if trimmed == "" {
		return p != ""
	}
	if !windows {
		return false
	}
	if len(trimmed) == 2 && trimmed[1] == ':' && len(p) > len(trimmed) {
		c := trimmed[0]
		return c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z'
	}
	if strings.HasPrefix(p, "//") {
		parts := strings.Split(strings.TrimPrefix(trimmed, "//"), "/")
		return len(parts) == 2 && parts[0] != "" && parts[1] != ""
	}
	return false
}

func remoteCopyName(p string, windows bool) (string, error) {
	name, err := copyName(path.Base(p))
	if err != nil {
		return "", err
	}
	if isRemoteRoot(p, windows) {
		return "", nil
	}
	return name, nil
}

func remoteStatPath(p string, windows bool) string {
	if isRemoteRoot(p, windows) {
		return p
	}
	return trimRemoteSeparators(p)
}

func cleanRemoteDestination(p string, windows bool) string {
	if isRemoteRoot(p, windows) {
		return p
	}
	return path.Clean(p)
}
