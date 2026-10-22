package transfer

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestResultDestinationOutput(t *testing.T) {
	for _, tt := range []struct {
		direction, local, want string
		files                  int
	}{
		{"upload", "/source", "/remote", 1},
		{"download", "/local", "/local", 1},
		{"download", "/local", "/local", 2},
		{"relay", "", "/remote", 2},
		{"download", "", "/remote", 1},
	} {
		t.Run(tt.direction+tt.local, func(t *testing.T) {
			result := &Result{Direction: tt.direction, Remote: "/remote", Local: tt.local, Size: 7, Files: tt.files, Engine: "sftp", Duration: "1ms"}
			if got := result.Pretty(); !strings.HasPrefix(got, tt.want+" ") {
				t.Fatalf("pretty = %q", got)
			}
			data, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(data, &decoded); err != nil {
				t.Fatal(err)
			}
			local, exists := decoded["local"]
			if tt.local == "" && exists || tt.local != "" && local != tt.local {
				t.Fatalf("json = %s", data)
			}
			if decoded["remote"] != result.Remote {
				t.Fatalf("json = %s", data)
			}
		})
	}
}
