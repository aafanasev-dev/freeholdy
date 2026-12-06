package core

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aafanasev-dev/freeholdy/internal/config"
)

func waitIdle(t *testing.T, arch string) {
	t.Helper()
	for i := 0; i < 200 && AgentFetching(arch); i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if AgentFetching(arch) {
		t.Fatal("fetch did not finish")
	}
}

func TestAgentStoreFetchesOncePerArchAndBacksOff(t *testing.T) {
	config.Load(filepath.Join(t.TempDir(), "absent.env"))
	config.S.DataDir = t.TempDir()
	SetMainVersion("9.9.9-abc1234")
	defer SetMainVersion("")
	savedFetcher := agentFetcher
	defer func() { agentFetcher = savedFetcher }()
	defer func() {
		agentMu.Lock()
		agentFiles, agentFetch, agentFailure = map[string]*AgentFile{}, map[string]bool{}, map[string]agentFailRec{}
		agentMu.Unlock()
	}()

	var calls atomic.Int32
	release := make(chan struct{})
	agentFetcher = func(arch, version string) error {
		calls.Add(1)
		<-release
		if arch == "arm64" {
			return errors.New("no build container")
		}
		os.MkdirAll(agentStoreDir(arch), 0o755)
		return os.WriteFile(agentPath(arch, version), []byte("agent"), 0o755)
	}

	// Concurrent asks while a fetch runs start exactly one.
	for i := 0; i < 5; i++ {
		if f, _ := AgentBinary("amd64"); f != nil {
			t.Fatal("ready before the fetch finished")
		}
	}
	close(release)
	waitIdle(t, "amd64")
	if calls.Load() != 1 {
		t.Fatalf("fetches: %d", calls.Load())
	}
	f, _ := AgentBinary("amd64")
	if f == nil || f.Size != 5 || f.Version != "9.9.9-abc1234" {
		t.Fatalf("ready file: %+v", f)
	}

	// A failure is reported and not retried inside the back-off.
	AgentBinary("arm64")
	waitIdle(t, "arm64")
	if f, msg := AgentBinary("arm64"); f != nil || msg == "" {
		t.Fatalf("failure not reported: %v %q", f, msg)
	}
	if calls.Load() != 2 {
		t.Fatalf("retried inside the back-off: %d fetches", calls.Load())
	}
	// Unknown architectures are never fetched.
	if f, _ := AgentBinary("riscv64"); f != nil || calls.Load() != 2 {
		t.Fatal("fetched an unsupported architecture")
	}
}
