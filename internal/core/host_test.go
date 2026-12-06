package core

import (
	"errors"
	"testing"

	"github.com/aafanasev-dev/freeholdy/internal/host"
	"github.com/aafanasev-dev/freeholdy/internal/models"
	"github.com/aafanasev-dev/freeholdy/internal/runner"
)

// A project bound to a node must never fall back to the main machine.
func TestHostForFailsClosed(t *testing.T) {
	saved := NodeHost
	defer func() { NodeHost = saved }()

	id := int64(7)
	onNode := &models.Project{Name: "app", NodeID: &id}
	if h := HostFor(&models.Project{Name: "local"}); h.Name() != "" {
		t.Fatalf("a project without a node runs on %q", h.Name())
	}

	for _, setup := range []struct {
		why string
		fn  func(int64) host.Host
	}{
		{"node layer not started", nil},
		{"node row missing", func(int64) host.Host { return nil }},
	} {
		NodeHost = setup.fn
		h := HostFor(onNode)
		if h.Name() == "" {
			t.Fatalf("%s: fell back to the main machine", setup.why)
		}
		if r := h.Run(runner.Cmd{Argv: []string{"docker", "ps"}}); r.OK() || !errors.Is(r.Err, host.ErrUnreachable) {
			t.Fatalf("%s: Run did not fail as unreachable: %+v", setup.why, r)
		}
		if _, err := h.Start(host.StartCmd{Argv: []string{"true"}}); !errors.Is(err, host.ErrUnreachable) {
			t.Fatalf("%s: Start did not fail: %v", setup.why, err)
		}
	}
}
