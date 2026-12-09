package daemon

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/Deivisan/OpenBot-Server/go/internal/connectors"
)

// TestWireWhatsAppEngineHermetic wires the engine on a bare daemon
// (no turns, no store): the whatsmeow transport root is created
// under the temp userData, the adapter receives the engine (empty
// overview, no accounts to restore from the empty credential
// store, so Load touches no network), and shutdown is idempotent.
func TestWireWhatsAppEngineHermetic(t *testing.T) {
	userData := t.TempDir()
	d := &Daemon{userData: userData}

	reg := connectors.NewRegistry()
	reg.CredentialStore = &connectors.MemoryMessagingCredentialStore{}
	svc := &connectors.Service{Messaging: reg}
	adapter := connectors.NewWhatsAppEngineAdapter(nil)

	d.wireWhatsAppEngine(svc, adapter)
	if d.whatsAppEngine == nil {
		t.Fatal("wireWhatsAppEngine left whatsAppEngine nil")
	}
	if info, err := os.Stat(filepath.Join(userData, "whatsapp")); err != nil || !info.IsDir() {
		t.Fatalf("transport root = %v, %v, want a directory under userData", info, err)
	}
	// The adapter now delegates to the engine: no linked accounts,
	// so the overview is the engine's honest empty shape.
	ov := adapter.Overview()
	if ov.Connections == nil || ov.Accounts == nil || len(ov.Connections) != 0 || len(ov.Accounts) != 0 {
		t.Fatalf("adapter overview after wiring = %+v, want empty non-nil", ov)
	}
	if st := adapter.LinkState(); st.Status != "idle" {
		t.Fatalf("adapter link state after wiring = %+v, want idle", st)
	}

	// A second wiring is refused instead of leaking the first engine.
	first := d.whatsAppEngine
	d.wireWhatsAppEngine(svc, adapter)
	if d.whatsAppEngine != first {
		t.Fatal("second wireWhatsAppEngine replaced the engine")
	}

	d.shutdownWhatsAppEngine()
	if d.whatsAppEngine != nil {
		t.Fatal("shutdownWhatsAppEngine left whatsAppEngine set")
	}
	// Idempotent: a second shutdown is a no-op.
	d.shutdownWhatsAppEngine()

	// A shut-down engine keeps answering the honest shapes through
	// the adapter (Load/LinkStart on a closed engine refuse, they
	// must not panic). LinkStart with a nil-transport check is not
	// what this asserts: the wired engine has a transport, so only
	// the closed-engine refusal is exercised, via a fresh adapter
	// over the same engine… the engine is closed, so LinkStart
	// must refuse rather than start a session.
	if _, err := adapter.LinkStart(context.Background(), "qr", "", false); err == nil {
		t.Fatal("LinkStart after shutdown succeeded, want a refusal")
	}
}

// TestWireWhatsAppEngineGuards: nil inputs and a zero daemon are
// total no-ops (the helper must never panic a half-built daemon).
func TestWireWhatsAppEngineGuards(t *testing.T) {
	d := &Daemon{}
	d.wireWhatsAppEngine(nil, nil)
	d.shutdownWhatsAppEngine()
	if d.whatsAppEngine != nil {
		t.Fatal("zero daemon gained an engine from nil wiring")
	}

	// Adapter without a userData dir: refused, adapter untouched.
	d2 := &Daemon{}
	adapter := connectors.NewWhatsAppEngineAdapter(nil)
	d2.wireWhatsAppEngine(&connectors.Service{Messaging: connectors.NewRegistry()}, adapter)
	if d2.whatsAppEngine != nil {
		t.Fatal("wiring without userData created an engine")
	}
	if _, err := adapter.LinkStart(context.Background(), "qr", "", false); err == nil {
		t.Fatal("adapter gained an engine from a refused wiring")
	}
}

// TestBuildWhatsAppEngineNilTransportHonest: an engine built with
// no transport (the pre-whatsmeow state) answers the legacy
// honest shapes and Load is a no-op.
func TestBuildWhatsAppEngineNilTransportHonest(t *testing.T) {
	engine := buildWhatsAppEngine(context.Background(), whatsappEngineDeps{})
	defer func() {
		if err := engine.Shutdown(context.Background()); err != nil {
			t.Fatalf("Shutdown: %v", err)
		}
	}()
	if err := engine.Load(context.Background()); err != nil {
		t.Fatalf("Load with no transport = %v, want nil", err)
	}
	adapter := connectors.NewWhatsAppEngineAdapter(engine)
	if _, err := adapter.LinkStart(context.Background(), "qr", "", false); err == nil {
		t.Fatal("LinkStart with no transport succeeded")
	}
	if st := adapter.LinkState(); st.Status != "idle" {
		t.Fatalf("LinkState = %+v, want idle", st)
	}
}
