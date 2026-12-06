package session

import (
	"os"
	"testing"
)

// TestMain gives the package's tests a home of their own, so nothing they
// do (token logs, spend, the queue) lands in the real ~/.machinefriends.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "mf-test-home-")
	if err != nil {
		panic(err)
	}
	os.Setenv("MF_HOME", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
