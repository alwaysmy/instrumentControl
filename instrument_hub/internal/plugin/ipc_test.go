package plugin

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	want := rpcRequest{ID: "1", Method: "execute", Params: json.RawMessage(`{"op":"set_output"}`)}
	if err := writeFrame(&buf, want); err != nil {
		t.Fatal(err)
	}
	var got rpcRequest
	if err := readFrame(&buf, &got); err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.Method != want.Method || string(got.Params) != string(want.Params) {
		t.Fatalf("frame mismatch: %#v", got)
	}
}

func TestDiscoverManifest(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "fake-psu")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"fake-psu","name":"Fake","version":"0.1.0","api_version":"1","entry":"worker","operations":[]}`
	if err := os.WriteFile(filepath.Join(dir, "plugin.json"), []byte(manifest), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Discover(root)
	if err != nil {
		t.Fatal(err)
	}
	if got["fake-psu"].Entry != "worker" {
		t.Fatalf("bad manifest: %#v", got)
	}
}

func TestServeWorkerInitializeAndState(t *testing.T) {
	var input bytes.Buffer
	for _, req := range []rpcRequest{
		{ID: "1", Method: "initialize"},
		{ID: "2", Method: "read_state"},
		{ID: "3", Method: "close"},
	} {
		if err := writeFrame(&input, req); err != nil {
			t.Fatal(err)
		}
	}
	var output bytes.Buffer
	if err := ServeWorker(&input, &output, func(WorkerConfig) (Runtime, error) { return NewFakePSU(), nil }); err != nil {
		t.Fatal(err)
	}
	var initResp rpcResponse
	if err := readFrame(&output, &initResp); err != nil {
		t.Fatal(err)
	}
	if initResp.Error != nil {
		t.Fatal(initResp.Error)
	}
	var manifest Manifest
	if err := json.Unmarshal(initResp.Result, &manifest); err != nil || manifest.ID != "fake-psu" {
		t.Fatalf("bad initialize: %#v %v", manifest, err)
	}
	var stateResp rpcResponse
	if err := readFrame(&output, &stateResp); err != nil {
		t.Fatal(err)
	}
	var state map[string]map[string]any
	if err := json.Unmarshal(stateResp.Result, &state); err != nil || state["output_enabled"]["value"] != false {
		t.Fatalf("bad state: %#v %v", state, err)
	}
}
