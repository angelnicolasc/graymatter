package rpc

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"
)

type configTestBackend struct{ Backend }

func (configTestBackend) NativeVectorIndexInMemory() bool { return true }

func TestDaemonConfigPingWireCompatibility(t *testing.T) {
	s := NewServer(configTestBackend{}, nil)
	entries := []ConfigEntry{{Name: "kg.auto", Class: "setting", Value: "true", Source: "store"}}
	s.SetDaemonConfig("my-project", func() []ConfigEntry { return entries })
	var resp PingResponse
	if err := s.Ping(&PingRequest{}, &resp); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var legacy struct {
		Protocol     string
		Capabilities []string
	}
	if err := json.Unmarshal(data, &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Protocol != "graymatter-rpc/1" || !slices.Contains(legacy.Capabilities, NativeVectorIndexV1) ||
		!slices.Contains(legacy.Capabilities, "daemon-config-v1") {
		t.Fatal("legacy clients must still see the protocol and native index capability")
	}
	var wire struct {
		Config    []map[string]string
		StartedBy string
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"name": "kg.auto", "class": "setting", "value": "true", "source": "store"}
	if wire.StartedBy != "my-project" || len(wire.Config) != 1 || !maps.Equal(wire.Config[0], want) {
		t.Fatal("unexpected configuration fields in Ping")
	}
	entries[0].Value = "false"
	if len(resp.Config) != 1 || resp.Config[0].Value != "true" {
		t.Fatal("a previous response changed with the source")
	}
	if err := s.Ping(&PingRequest{}, &resp); err != nil {
		t.Fatal(err)
	}
	if len(resp.Config) != 1 || resp.Config[0].Value != "false" {
		t.Fatal("Ping did not refresh the configuration snapshot")
	}

	// Reuse the response to catch stale fields when reporting is disabled.
	if err := NewServer(configTestBackend{}, nil).Ping(&PingRequest{}, &resp); err != nil {
		t.Fatal(err)
	}
	data, err = json.Marshal(resp)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["Config"] != nil || fields["StartedBy"] != nil || slices.Contains(resp.Capabilities, DaemonConfigV1) {
		t.Fatal("a server without a configuration source advertised one")
	}
}

func TestDaemonConfigClientSnapshot(t *testing.T) {
	c := new(Client)
	checkUnavailable := func() {
		t.Helper()
		if entries, by, ok := c.DaemonConfig(); ok || by != "" || entries != nil {
			t.Fatal("client used configuration without a negotiated capability")
		}
	}
	checkUnavailable()
	resp := PingResponse{
		Protocol:     Protocol,
		Capabilities: []string{DaemonConfigV1},
		StartedBy:    "project-a",
		Config:       []ConfigEntry{{Name: "embedding.family", Class: "identity", Value: "keyword", Source: "default"}},
	}
	if err := c.acceptPing(resp); err != nil {
		t.Fatal(err)
	}
	resp.Config[0].Value = "changed"
	for range 2 {
		entries, by, ok := c.DaemonConfig()
		if !ok || by != "project-a" || len(entries) != 1 || entries[0].Value != "keyword" {
			t.Fatal("cached configuration was lost or aliased")
		}
		entries[0].Value = "changed"
	}
	resp.Capabilities = nil
	if err := c.acceptPing(resp); err != nil {
		t.Fatal(err)
	}
	checkUnavailable()
}
