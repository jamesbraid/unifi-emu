package emu

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/jamesbraid/unifi-emu/inform"
)

// captureFile gives d a capture sink writing to a fresh file and returns the
// file's path. The sink is per device, so no other test sees it.
func captureFile(t *testing.T, d *device) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "capture.ndjson")
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	d.capture = &captureSink{f: f}
	return path
}

// A command answer goes out on one inform only. The capture used to build the
// payload a second time after EncodeInform had taken the answer, so the
// record of the inform that carried it showed an inform without it.
func TestCaptureRecordsThePayloadThatWasSent(t *testing.T) {
	var sent []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if pkt, err := inform.Decode(body, adoptKey); err == nil {
			sent = pkt.Payload
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)

	d, err := newDevice(ugwSpec(), srv.URL+"/inform")
	if err != nil {
		t.Fatal(err)
	}
	path := captureFile(t, d)
	d.applyResponse([]byte(`{"_type":"cmd","cmd":"set-adopt","key":"` + adoptKey + `"}`))
	d.applyResponse([]byte(`{"_type":"cmd","cmd":"wg-genkeypair","request_id":"r1"}`))
	d.informOnce(context.Background())
	srv.Close() // the handler has returned; sent is safe to read

	if sent == nil {
		t.Fatal("the controller decoded no inform")
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var rec captureRecord
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if err := json.Unmarshal(sc.Bytes(), &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Direction == "inform" {
			break
		}
	}
	if rec.Direction != "inform" {
		t.Fatal("no inform record in the capture")
	}
	if !bytes.Equal(rec.Body, sent) {
		t.Errorf("captured inform differs from the one sent:\ncaptured %s\nsent     %s", rec.Body, sent)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body, &m); err != nil {
		t.Fatal(err)
	}
	if m["notif_reason"] != "cmd" {
		t.Errorf("captured inform has no command answer: notif_reason = %v", m["notif_reason"])
	}
}
