package transfer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
)

func TestCopyName(t *testing.T) {
	for _, tt := range []struct {
		base, want string
		parent     bool
	}{
		{"dir", "dir", false}, {"文件 name", "文件 name", false},
		{".", "", false}, {"/", "", false}, {`\`, "", false}, {"..", "", true},
	} {
		t.Run(tt.base, func(t *testing.T) {
			got, err := copyName(tt.base)
			if got != tt.want || errors.Is(err, ErrParentSource) != tt.parent {
				t.Fatalf("got %q, %v", got, err)
			}
		})
	}
}

func TestResolveTarget(t *testing.T) {
	// Each row supplies expectations for missing/dir/file, independently of the resolver.
	for _, tt := range []struct {
		recursive, trailing bool
		name                string
		wants               [3]string
	}{
		{false, false, "src", [3]string{"dst", "dst/src", "dst"}},
		{false, true, "src", [3]string{"dst/src", "dst/src", "ERR"}},
		{true, false, "src", [3]string{"dst", "dst/src", "ERR"}},
		{true, true, "src", [3]string{"dst/src", "dst/src", "ERR"}},
		{false, false, "", [3]string{"dst", "dst", "dst"}},
		{false, true, "", [3]string{"dst", "dst", "ERR"}},
		{true, false, "", [3]string{"dst", "dst", "ERR"}},
		{true, true, "", [3]string{"dst", "dst", "ERR"}},
	} {
		for kind, want := range tt.wants {
			t.Run(fmt.Sprintf("recursive=%t/trailing=%t/name=%s/kind=%d", tt.recursive, tt.trailing, tt.name, kind), func(t *testing.T) {
				got, err := resolveTarget("dst", tt.name, tt.trailing, PathKind(kind), tt.recursive, path.Join)
				if want == "ERR" {
					var notDir *DestinationNotDirError
					if !errors.As(err, &notDir) || notDir.Path != "dst" {
						t.Fatalf("error = %v", err)
					}
				} else if err != nil || got != want {
					t.Fatalf("got %q, %v; want %q", got, err, want)
				}
			})
		}
	}
}

func TestRelUnder(t *testing.T) {
	for _, tt := range []struct {
		root, p, want string
		ok            bool
	}{
		{"/a", "/a/x", "x", true}, {"/a/", "/a/x", "x", true},
		{"/", "/a/x", "a/x", true}, {"/", "//a/x", "a/x", true},
		{"/a/", "/a//x/y", "x/y", true}, {"/a", "/a", ".", true},
		{".", "./x", "x", true}, {"a/.", "a/x", "x", true},
		{"a", "a/../b", "", false}, {"/a", "/ab/x", "", false},
		{"/a", "/b/x", "", false}, {".", "../x", "", false},
		{"/a", "a/x", "", false}, {".", "/x", "", false},
		{"C:/a/", "C:/a//x", "x", true},
	} {
		t.Run(tt.root+"_"+tt.p, func(t *testing.T) {
			got, ok := relUnder(tt.root, tt.p)
			if got != tt.want || ok != tt.ok {
				t.Fatalf("got %q, %t; want %q, %t", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestValidateRecursiveSource(t *testing.T) {
	for _, p := range []string{"..", "../", "foo/..", `..\`, `C:\foo\..\`, "a/..//"} {
		if !errors.Is(ValidateRecursiveSource(p), ErrParentSource) {
			t.Errorf("accepted %q", p)
		}
	}
	for _, p := range []string{".", "./", "src/.", "../src", "/", `C:\`, "src/", "..."} {
		if err := ValidateRecursiveSource(p); err != nil {
			t.Errorf("rejected %q: %v", p, err)
		}
	}
}

func TestResolveLocalTarget(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	sep := string(os.PathSeparator)
	for _, tt := range []struct {
		dst, want       string
		recursive, fail bool
	}{
		{dir, filepath.Join(dir, "src"), false, false},
		{dir + sep, filepath.Join(dir, "src"), true, false},
		{filepath.Join(dir, "new"), filepath.Join(dir, "new"), true, false},
		{filepath.Join(dir, "new") + sep, filepath.Join(dir, "new", "src"), false, false},
		{file, file, false, false}, {file, "", true, true}, {file + sep, "", false, true},
	} {
		got, err := resolveLocalTarget(tt.dst, "src", tt.recursive)
		if tt.fail {
			var notDir *DestinationNotDirError
			if !errors.As(err, &notDir) {
				t.Fatalf("%q: %v", tt.dst, err)
			}
		} else if err != nil || got != tt.want {
			t.Fatalf("%q: got %q, %v", tt.dst, got, err)
		}
	}
}

func TestNormalizeRemotePath(t *testing.T) {
	for _, tt := range []struct {
		p, want string
		windows bool
	}{
		{`C:\work\dir\`, "C:/work/dir/", true},
		{`C:/work/dir/`, "C:/work/dir/", true},
		{`\\server\share\dir\`, "//server/share/dir/", true},
		{`dir\name`, `dir\name`, false},
		{`/space 文件/`, `/space 文件/`, false},
	} {
		if got := normalizeRemotePath(tt.p, tt.windows); got != tt.want {
			t.Fatalf("normalize(%q) = %q", tt.p, got)
		}
	}
}

func TestResolveLocalContents(t *testing.T) {
	dir := t.TempDir()
	for _, dst := range []string{dir, filepath.Join(dir, "missing"), filepath.Join(dir, "missing") + string(os.PathSeparator)} {
		got, err := resolveLocalTarget(dst, "", true)
		if err != nil || got != dst {
			t.Fatalf("resolve(%q) = %q, %v", dst, got, err)
		}
	}
}

func TestResolveRemoteStatError(t *testing.T) {
	denied := errors.New("permission denied")
	_, err := resolveRemoteTarget(context.Background(), "/dst/", "src", true, func(context.Context, string) (PathKind, error) { return PathMissing, denied })
	if !errors.Is(err, denied) {
		t.Fatalf("error = %v", err)
	}
}

func TestRemoteRootSemantics(t *testing.T) {
	for _, tt := range []struct {
		p, name, statPath, clean string
		windows                  bool
	}{
		{"/", "", "/", "/", false},
		{"C:/", "", "C:/", "C:/", true},
		{"C:", "C:", "C:", "C:", true},
		{"C:/dir/", "dir", "C:/dir", "C:/dir", true},
		{"//server/share/", "", "//server/share/", "//server/share/", true},
		{"//server/share/dir/", "dir", "//server/share/dir", "/server/share/dir", true},
		{"C:/", "C:", "C:", "C:", false},
	} {
		t.Run(tt.p+fmt.Sprint(tt.windows), func(t *testing.T) {
			name, err := remoteCopyName(tt.p, tt.windows)
			if err != nil || name != tt.name {
				t.Fatalf("name = %q, %v", name, err)
			}
			if got := remoteStatPath(tt.p, tt.windows); got != tt.statPath {
				t.Fatalf("stat path = %q", got)
			}
			if got := cleanRemoteDestination(tt.p, tt.windows); got != tt.clean {
				t.Fatalf("clean path = %q", got)
			}
		})
	}
}

func TestRemoteCopyNameRejectsParent(t *testing.T) {
	for _, p := range []string{"..", "C:/dir/..", "//server/../"} {
		if _, err := remoteCopyName(p, true); !errors.Is(err, ErrParentSource) {
			t.Fatalf("accepted %q: %v", p, err)
		}
	}
}
