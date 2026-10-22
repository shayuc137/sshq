package transfer

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"testing"

	"github.com/pkg/sftp"
)

func memorySFTP(t *testing.T) *sftpEngine {
	t.Helper()
	serverConn, clientConn := net.Pipe()
	server := sftp.NewRequestServer(serverConn, sftp.InMemHandler())
	done := make(chan error, 1)
	go func() { done <- server.Serve() }()
	client, err := sftp.NewClientPipe(clientConn, clientConn)
	if err != nil {
		serverConn.Close()
		clientConn.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		client.Close()
		clientConn.Close()
		server.Close()
		serverConn.Close()
		if err := <-done; err != nil && !errors.Is(err, io.EOF) {
			t.Errorf("SFTP server: %v", err)
		}
	})
	return &sftpEngine{client: client}
}

func writeRemote(t *testing.T, e *sftpEngine, p, content string) {
	t.Helper()
	if err := e.client.MkdirAll(path.Dir(p)); err != nil {
		t.Fatal(err)
	}
	f, err := e.client.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(f, content); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func remoteTree(t *testing.T, e *sftpEngine, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	w := e.client.Walk(root)
	for w.Step() {
		if err := w.Err(); err != nil {
			t.Fatal(err)
		}
		if w.Stat().IsDir() {
			tree[w.Path()] = "DIR"
			continue
		}
		f, err := e.client.Open(w.Path())
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(f)
		f.Close()
		if err != nil {
			t.Fatal(err)
		}
		tree[w.Path()] = string(data)
	}
	return tree
}

func localTree(t *testing.T, root string) map[string]string {
	t.Helper()
	tree := map[string]string{}
	err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if info.IsDir() {
			tree[rel] = "DIR"
			return nil
		}
		data, err := os.ReadFile(p)
		tree[rel] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestSFTPRecursiveUploadDestination(t *testing.T) {
	for _, tt := range []struct {
		name, dst, root                               string
		exists, mkdirs, contents, file, missingParent bool
	}{
		{name: "existing", dst: "/dest", root: "/dest/src", exists: true},
		{name: "existing slash", dst: "/dest/", root: "/dest/src", exists: true},
		{name: "missing", dst: "/dest", root: "/dest"},
		{name: "missing slash no mkdirs", dst: "/dest/", missingParent: true},
		{name: "missing slash mkdirs", dst: "/dest/", root: "/dest/src", mkdirs: true},
		{name: "contents", dst: "/dest/", root: "/dest", exists: true, contents: true},
		{name: "contents missing", dst: "/dest", root: "/dest", contents: true},
		{name: "file", dst: "/dest", file: true},
		{name: "file slash", dst: "/dest/", file: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := memorySFTP(t)
			e.mkdirs = tt.mkdirs
			src := filepath.Join(t.TempDir(), "src")
			if err := os.MkdirAll(filepath.Join(src, "empty"), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(src, "sub"), 0755); err != nil {
				t.Fatal(err)
			}
			for p, data := range map[string]string{"a": "alpha", "sub/b": "beta"} {
				if err := os.WriteFile(filepath.Join(src, p), []byte(data), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if tt.exists {
				if err := e.client.MkdirAll("/dest"); err != nil {
					t.Fatal(err)
				}
			}
			if tt.file {
				writeRemote(t, e, "/dest", "untouched")
			}
			src += string(os.PathSeparator)
			if tt.contents {
				src += "."
			}
			before := remoteTree(t, e, "/")
			r, err := e.UploadRecursive(context.Background(), src, tt.dst, nil)
			if tt.file || tt.missingParent {
				var notDir *DestinationNotDirError
				var parent *RemoteParentMissingError
				if tt.file && !errors.As(err, &notDir) || tt.missingParent && !errors.As(err, &parent) {
					t.Fatalf("error = %v", err)
				}
				if got := remoteTree(t, e, "/"); !reflect.DeepEqual(before, got) {
					t.Fatalf("failed copy mutated tree: %v", got)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if r.Remote != tt.root || r.Local != src || r.Files != 2 || r.Size != 9 || r.Direction != "upload" {
				t.Fatalf("result = %+v", r)
			}
			want := map[string]string{tt.root: "DIR", path.Join(tt.root, "a"): "alpha", path.Join(tt.root, "empty"): "DIR", path.Join(tt.root, "sub"): "DIR", path.Join(tt.root, "sub/b"): "beta"}
			if got := remoteTree(t, e, tt.root); !reflect.DeepEqual(got, want) {
				t.Fatalf("tree = %v; want %v", got, want)
			}
			if hasRemoteTrailingSeparator(tt.dst) {
				first := remoteTree(t, e, "/")
				if _, err := e.UploadRecursive(context.Background(), src, tt.dst, nil); err != nil {
					t.Fatal(err)
				}
				if got := remoteTree(t, e, "/"); !reflect.DeepEqual(first, got) {
					t.Fatalf("retry changed tree: %v", got)
				}
			}
		})
	}
}

func TestSFTPRecursiveDownloadDestination(t *testing.T) {
	for _, tt := range []struct {
		name                          string
		exists, slash, contents, file bool
	}{
		{name: "existing", exists: true}, {name: "existing slash", exists: true, slash: true},
		{name: "missing"}, {name: "missing slash", slash: true},
		{name: "contents", contents: true, exists: true, slash: true}, {name: "contents missing", contents: true},
		{name: "file", file: true}, {name: "file slash", file: true, slash: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			e := memorySFTP(t)
			writeRemote(t, e, "/src/a", "alpha")
			writeRemote(t, e, "/src/sub/b", "beta")
			if err := e.client.MkdirAll("/src/empty"); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(t.TempDir(), "dest")
			if tt.exists {
				if err := os.Mkdir(dst, 0755); err != nil {
					t.Fatal(err)
				}
			}
			if tt.file {
				if err := os.WriteFile(dst, []byte("untouched"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			root := dst
			if !tt.contents && (tt.exists || tt.slash) {
				root = filepath.Join(dst, "src")
			}
			if tt.slash {
				dst += string(os.PathSeparator)
			}
			src := "/src/"
			if tt.contents {
				src += "."
			}
			r, err := e.DownloadRecursive(context.Background(), src, dst, nil)
			if tt.file {
				var notDir *DestinationNotDirError
				if !errors.As(err, &notDir) {
					t.Fatalf("error = %v", err)
				}
				data, err := os.ReadFile(filepath.Clean(dst))
				if err != nil || string(data) != "untouched" {
					t.Fatalf("destination changed: %q, %v", data, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Clean(r.Local) != root || r.Remote != src || r.Files != 2 || r.Size != 9 || r.Direction != "download" {
				t.Fatalf("result = %+v", r)
			}
			want := map[string]string{".": "DIR", "a": "alpha", "sub": "DIR", "sub/b": "beta", "empty": "DIR"}
			if got := localTree(t, root); !reflect.DeepEqual(got, want) {
				t.Fatalf("tree = %v", got)
			}
			if tt.slash {
				first := localTree(t, filepath.Clean(dst))
				if _, err := e.DownloadRecursive(context.Background(), src, dst, nil); err != nil {
					t.Fatal(err)
				}
				if got := localTree(t, filepath.Clean(dst)); !reflect.DeepEqual(first, got) {
					t.Fatalf("retry changed tree: %v", got)
				}
			}
		})
	}
}

func TestSFTPRecursiveFile(t *testing.T) {
	e := memorySFTP(t)
	local := filepath.Join(t.TempDir(), "a.txt")
	if err := os.WriteFile(local, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := e.client.MkdirAll("/dest"); err != nil {
		t.Fatal(err)
	}
	r, err := e.UploadRecursive(context.Background(), local, "/dest", nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Remote != "/dest/a.txt" || r.Local != local || r.Files != 1 || r.Size != 7 {
		t.Fatalf("upload = %+v", r)
	}
	dst := filepath.Join(t.TempDir(), "new") + string(os.PathSeparator)
	r, err = e.DownloadRecursive(context.Background(), "/dest/a.txt", dst, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Local != filepath.Join(dst, "a.txt") || r.Remote != "/dest/a.txt" || r.Files != 1 || r.Size != 7 {
		t.Fatalf("download = %+v", r)
	}
	data, err := os.ReadFile(r.Local)
	if err != nil || string(data) != "payload" {
		t.Fatalf("payload = %q, %v", data, err)
	}
}

func TestSFTPSingleFileDestination(t *testing.T) {
	for _, dst := range []string{"/dest", "/dest/", "/new", "/new/"} {
		t.Run(dst, func(t *testing.T) {
			e := memorySFTP(t)
			e.mkdirs = true
			if err := e.client.MkdirAll("/dest"); err != nil {
				t.Fatal(err)
			}
			local := filepath.Join(t.TempDir(), "a")
			if err := os.WriteFile(local, []byte("data"), 0600); err != nil {
				t.Fatal(err)
			}
			root := dst
			if dst != "/new" {
				root = path.Join(dst, "a")
			}
			r, err := e.Upload(context.Background(), local, dst, nil)
			if err != nil {
				t.Fatal(err)
			}
			if r.Remote != root || r.Local != local {
				t.Fatalf("upload = %+v", r)
			}
			target := filepath.Join(t.TempDir(), "new") + string(os.PathSeparator)
			r, err = e.Download(context.Background(), root, target, nil)
			if err != nil {
				t.Fatal(err)
			}
			if r.Remote != root || r.Local != filepath.Join(target, path.Base(root)) {
				t.Fatalf("download = %+v", r)
			}
			data, err := os.ReadFile(r.Local)
			if err != nil || string(data) != "data" {
				t.Fatalf("download data = %q, %v", data, err)
			}
		})
	}
}

func TestSFTPRecursiveInvalidSourceDoesNotCreateDestination(t *testing.T) {
	e := memorySFTP(t)
	for _, src := range []string{"/missing", "/src/.."} {
		dst := filepath.Join(t.TempDir(), "dest")
		if _, err := e.DownloadRecursive(context.Background(), src, dst, nil); err == nil {
			t.Fatalf("accepted %q", src)
		}
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("created local destination: %v", err)
		}
	}
	for _, src := range []string{filepath.Join(t.TempDir(), "missing"), ".."} {
		if _, err := e.UploadRecursive(context.Background(), src, "/dest", nil); err == nil {
			t.Fatalf("accepted %q", src)
		}
		if _, err := e.client.Stat("/dest"); !os.IsNotExist(err) {
			t.Fatalf("created remote destination: %v", err)
		}
	}
}

func TestSFTPRecursiveRootAndListFiles(t *testing.T) {
	e := memorySFTP(t)
	writeRemote(t, e, "/a", "alpha")
	writeRemote(t, e, "/sub/b", "beta")
	if err := e.client.MkdirAll("/empty"); err != nil {
		t.Fatal(err)
	}
	files, err := e.ListFiles(context.Background(), "/")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	if !reflect.DeepEqual(files, []string{"a", "sub/b"}) {
		t.Fatalf("files = %v", files)
	}
	dst := t.TempDir()
	r, err := e.DownloadRecursive(context.Background(), "/", dst, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Local != dst {
		t.Fatalf("result = %+v", r)
	}
	want := map[string]string{".": "DIR", "a": "alpha", "sub": "DIR", "sub/b": "beta", "empty": "DIR"}
	if got := localTree(t, dst); !reflect.DeepEqual(got, want) {
		t.Fatalf("tree = %v", got)
	}
}

func TestSFTPRecursiveDoesNotResolveEachFile(t *testing.T) {
	t.Run("upload", func(t *testing.T) {
		e := memorySFTP(t)
		src := filepath.Join(t.TempDir(), "src")
		if err := os.Mkdir(src, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "a"), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
		writeRemote(t, e, "/dest/src/a/keep", "untouched")
		before := remoteTree(t, e, "/dest")
		if _, err := e.UploadRecursive(context.Background(), src, "/dest/", nil); err == nil {
			t.Fatal("copied a file into a conflicting directory")
		}
		if got := remoteTree(t, e, "/dest"); !reflect.DeepEqual(got, before) {
			t.Fatalf("tree changed: %v", got)
		}
	})
	// The rename fallback removes its target first; an empty directory must
	// survive that rather than be swapped for the file.
	t.Run("upload onto empty directory", func(t *testing.T) {
		e := memorySFTP(t)
		src := filepath.Join(t.TempDir(), "src")
		if err := os.Mkdir(src, 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "a"), []byte("new"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := e.client.MkdirAll("/dest/src/a"); err != nil {
			t.Fatal(err)
		}
		before := remoteTree(t, e, "/dest")
		_, err := e.UploadRecursive(context.Background(), src, "/dest/", nil)
		if !errors.Is(err, ErrDestinationIsDir) {
			t.Fatalf("err = %v, want ErrDestinationIsDir", err)
		}
		if got := remoteTree(t, e, "/dest"); !reflect.DeepEqual(got, before) {
			t.Fatalf("tree changed: %v", got)
		}
	})
	t.Run("download", func(t *testing.T) {
		e := memorySFTP(t)
		writeRemote(t, e, "/src/a", "new")
		dst := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dst, "src", "a"), 0755); err != nil {
			t.Fatal(err)
		}
		before := localTree(t, dst)
		if _, err := e.DownloadRecursive(context.Background(), "/src", dst, nil); err == nil {
			t.Fatal("copied a file into a conflicting directory")
		}
		if got := localTree(t, dst); !reflect.DeepEqual(got, before) {
			t.Fatalf("tree changed: %v", got)
		}
	})
}

func TestSFTPWindowsDestinationNormalization(t *testing.T) {
	e := memorySFTP(t)
	e.windows = true
	writeRemote(t, e, "/dest/existing", "data")
	got, err := e.ResolveDestination(context.Background(), `\dest\`, "a")
	if err != nil || got != "/dest/a" {
		t.Fatalf("destination = %q, %v", got, err)
	}
	got, err = e.PrepareRecursiveDestination(context.Background(), `\dest\`, "src")
	if err != nil || got != "/dest/src" {
		t.Fatalf("recursive destination = %q, %v", got, err)
	}
}

func TestSFTPWindowsDriveRootContents(t *testing.T) {
	if runtime.GOOS == "windows" {
		// pkg/sftp's request server cleans paths with the host's filepath
		// package, which rewrites "C:" to "C:." on Windows, so the in-memory
		// server cannot model a remote drive root there. The engine side is
		// pure slash-path code and is exercised by this test on other hosts.
		t.Skip("in-memory SFTP server mangles drive-letter paths on Windows hosts")
	}
	src, dst := memorySFTP(t), memorySFTP(t)
	src.windows, dst.windows = true, true
	writeRemote(t, src, "C:/a", "alpha")
	local := t.TempDir()
	r, err := src.DownloadRecursive(context.Background(), `C:\`, local, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Local != local {
		t.Fatalf("download = %+v", r)
	}
	if got := localTree(t, local); !reflect.DeepEqual(got, map[string]string{".": "DIR", "a": "alpha"}) {
		t.Fatalf("tree = %v", got)
	}
	root, err := dst.PrepareRecursiveDestination(context.Background(), `D:\`, "")
	if err != nil || root != "D:/" {
		t.Fatalf("root = %q, %v", root, err)
	}
	r, err = relayWithEngines(context.Background(), src, dst, "C:/", "D:/", true, nil, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.Remote != "D:/" || r.Files != 1 || r.Size != 5 {
		t.Fatalf("relay = %+v", r)
	}
}
