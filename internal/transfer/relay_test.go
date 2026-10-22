package transfer

import (
	"context"
	"reflect"
	"testing"
)

func TestRelaySFTPDestination(t *testing.T) {
	for _, tt := range []struct {
		name, src, dst, root string
		recursive, exists    bool
	}{
		{"directory trailing source", "/src/", "/dest", "/dest", true, false},
		{"directory existing", "/src/", "/dest/", "/dest/src", true, true},
		{"contents", "/src/.", "/dest/", "/dest", true, true},
		{"recursive file", "/src/a", "/dest", "/dest/a", true, true},
		{"single file", "/src/a", "/dest", "/dest/a", false, true},
		{"single windows destination", "/src/a", `\dest\`, "/dest/a", false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := memorySFTP(t), memorySFTP(t)
			dst.windows = true
			writeRemote(t, src, "/src/a", "alpha")
			writeRemote(t, src, "/src/sub/b", "beta")
			if tt.exists {
				if err := dst.client.MkdirAll("/dest"); err != nil {
					t.Fatal(err)
				}
			}
			r, err := relayWithEngines(context.Background(), src, dst, tt.src, tt.dst, tt.recursive, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			if r.Remote != tt.root || r.Local != "" || r.Direction != "relay" || r.Engine != "sftp→sftp" {
				t.Fatalf("result = %+v", r)
			}
			if tt.src == "/src/a" {
				want := map[string]string{"/dest": "DIR", "/dest/a": "alpha"}
				if got := remoteTree(t, dst, "/dest"); !reflect.DeepEqual(got, want) {
					t.Fatalf("tree = %v", got)
				}
				if r.Files != 1 || r.Size != 5 {
					t.Fatalf("result = %+v", r)
				}
			} else {
				want := map[string]string{tt.root: "DIR", tt.root + "/a": "alpha", tt.root + "/sub": "DIR", tt.root + "/sub/b": "beta"}
				if got := remoteTree(t, dst, tt.root); !reflect.DeepEqual(got, want) {
					t.Fatalf("tree = %v", got)
				}
				if r.Files != 2 || r.Size != 9 {
					t.Fatalf("result = %+v", r)
				}
			}
		})
	}
}
