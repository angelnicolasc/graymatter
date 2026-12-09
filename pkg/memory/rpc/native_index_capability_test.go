package rpc

import (
	"net"
	"slices"
	"testing"
	"time"
)

// A daemon whose store builds the native index in memory says so in
// Ping; a backend that does not, including any legacy wrapper, does not.
func TestPingAdvertisesNativeVectorIndex(t *testing.T) {
	_, srv := startServer(t, "")
	var ping PingResponse
	if err := srv.Ping(&PingRequest{}, &ping); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(ping.Capabilities, NativeVectorIndexV1) {
		t.Fatalf("native store not advertised: %v", ping.Capabilities)
	}
	wrapped := NewServer(&legacyOnlyBackend{Backend: srv.backend}, nil)
	ping = PingResponse{}
	if err := wrapped.Ping(&PingRequest{}, &ping); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(ping.Capabilities, NativeVectorIndexV1) {
		t.Fatalf("legacy backend advertised the in-memory index: %v", ping.Capabilities)
	}
}

// A client reports an older daemon only after a Ping without the
// capability.
func TestClientReportsOlderDaemon(t *testing.T) {
	left, right := net.Pipe()
	defer right.Close()
	client := newClient(left, "pipe", DialOptions{CallTimeout: time.Second})
	client.owned = true
	defer client.Close()
	if client.OlderDaemon() {
		t.Fatal("older daemon reported before any Ping")
	}
	if err := client.acceptPing(PingResponse{Protocol: Protocol, Capabilities: []string{MaintenanceOnlyV1}}); err != nil {
		t.Fatal(err)
	}
	if !client.OlderDaemon() {
		t.Fatal("daemon without the capability not reported")
	}
	if err := client.acceptPing(PingResponse{Protocol: Protocol, Capabilities: []string{NativeVectorIndexV1}}); err != nil {
		t.Fatal(err)
	}
	if client.OlderDaemon() {
		t.Fatal("current daemon reported as older")
	}
}
