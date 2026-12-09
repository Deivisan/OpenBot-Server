package daemon

import (
	"fmt"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/teamapi"
)

// TestEmitSyncMessageAppendedWithoutHubOrBridge pins the glue
// contract: with no sync hub and no bridge (control-socket-only
// host) the append signal is a silent no-op — syncChanged /
// syncChangedLog already early-return on nil hub/glue, and the sync
// path never logs (unlike the bridge events). It also pins that a
// hub without a bridge still emits nothing (the frames have
// nowhere to go) and an empty agent id is dropped, all without
// panicking. The name/key mapping itself is pinned in teamapi's
// sync_msg_hooks_test.go with a fake flush; the hub fan-out is
// pinned by the sync transport tests.
func TestEmitSyncMessageAppendedWithoutHubOrBridge(t *testing.T) {
	var logged []string
	hook := func(format string, args ...any) {
		logged = append(logged, fmt.Sprintf(format, args...))
	}

	// No hub, no bridge.
	d := &Daemon{cfg: Config{Logf: hook}}
	d.emitSyncMessageAppended("a1")
	d.emitSyncMessageAppended("")
	if len(logged) != 0 {
		t.Fatalf("logged = %v, want silence (sync flushes never log)", logged)
	}

	// Hub present, bridge absent: still nothing to send, no panic,
	// no log.
	d2 := &Daemon{
		cfg:     Config{Logf: hook},
		syncHub: teamapi.NewSyncHub(nil, nil, nil),
	}
	d2.emitSyncMessageAppended("a1")
	if len(logged) != 0 {
		t.Fatalf("logged with hub but no bridge = %v, want silence", logged)
	}
}
