package cli

import (
	"fmt"
	"os"
	"testing"
)

// userDirEnv covers every variable Go consults for os.UserHomeDir,
// os.UserConfigDir and os.UserCacheDir across platforms. XDG_CONFIG_HOME
// alone is not enough: Windows reads %AppData% and macOS reads
// $HOME/Library/Application Support.
var userDirEnv = []string{"HOME", "USERPROFILE", "XDG_CONFIG_HOME", "XDG_CACHE_HOME", "APPDATA", "LOCALAPPDATA"}

// TestMain points every user-level directory at a throwaway tree. The root
// command's PersistentPreRun opens the app config, credential store, audit
// log and profile cache, and ipc.SocketPath lives under $HOME, so without
// this a test that executes a command reads (and may write) the developer's
// real sshq state, or talks to a daemon they have running.
func TestMain(m *testing.M) {
	base, err := os.MkdirTemp("", "sshq-cli-test-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "create isolated user dir:", err)
		os.Exit(1)
	}
	for _, key := range userDirEnv {
		os.Setenv(key, base)
	}
	code := m.Run()
	os.RemoveAll(base)
	os.Exit(code)
}

// setTestConfigDir gives one test its own os.UserConfigDir and returns it,
// for tests that write an app config the rest of the package must not see.
func setTestConfigDir(t *testing.T) string {
	t.Helper()
	base := t.TempDir()
	for _, key := range userDirEnv {
		t.Setenv(key, base)
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatalf("UserConfigDir: %v", err)
	}
	return dir
}
