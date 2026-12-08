package e2e

import (
	"net"
	"testing"
)

// udpSendtoAvailable probes whether this environment permits unconnected
// UDP (sendto). The build VM's sandbox blocks it (EPERM), which makes live
// WebRTC ICE impossible there; CI runners permit it. Live-transport tests
// skip when it is unavailable instead of failing on the environment.
// Mirrors the probe in internal/webrtc (bridge_test.go); it lives here too
// because _test.go helpers are not importable across packages.
func udpSendtoAvailable() bool {
	a, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer a.Close()
	b, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return false
	}
	defer b.Close()
	_, err = a.WriteTo([]byte("ping"), b.LocalAddr())
	return err == nil
}

// skipIfNoUDP skips a live-transport test when UDP sendto is blocked.
func skipIfNoUDP(t *testing.T) {
	t.Helper()
	if !udpSendtoAvailable() {
		t.Skip("UDP sendto is blocked in this sandbox (operation not permitted); live WebRTC ICE cannot run here. Runs in CI.")
	}
}
