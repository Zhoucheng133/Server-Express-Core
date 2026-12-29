package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// Block large data packets after the handshake to test cancellation during I/O.
type gatedConn struct {
	net.Conn
	reached chan struct{}
	release chan struct{}
}

func (c *gatedConn) Write(data []byte) (int, error) {
	if len(data) > 1024 {
		select {
		case c.reached <- struct{}{}:
		default:
		}
		<-c.release
	}
	return c.Conn.Write(data)
}

func testConnection(t *testing.T, gate ...*gatedConn) *SftpConnection {
	t.Helper()
	a, b := net.Pipe()
	t.Cleanup(func() { a.Close(); b.Close() })
	server, err := sftp.NewServer(a)
	if err != nil {
		t.Fatal(err)
	}
	go server.Serve()
	if len(gate) > 0 {
		gate[0].Conn = b
		b = gate[0]
	}
	client, err := sftp.NewClientPipe(b, b)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { client.Close() })
	return &SftpConnection{sftpCli: client}
}

func waitForTasks(t *testing.T, reg *taskRegistry) []taskSnapshot {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		entries := reg.list()
		active := false
		for _, e := range entries {
			active = active || e.Active
		}
		if !active {
			return entries
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("tasks timed out")
	return nil
}

func TestConcurrentTransfers(t *testing.T) {
	conn := testConnection(t)
	dir := t.TempDir()
	var reg taskRegistry
	var requests []transferRequest
	var contents [][]byte
	var targets []string
	for i := range 32 {
		src := filepath.Join(dir, fmt.Sprintf("src-%d", i))
		dst := filepath.Join(dir, fmt.Sprintf("dst-%d", i))
		data := bytes.Repeat([]byte{byte(i)}, i*16384)
		if err := os.WriteFile(src, data, 0600); err != nil {
			t.Fatal(err)
		}
		req := transferRequest{"upload", src, dst}
		if i%2 == 1 {
			req = transferRequest{"download", dst, src}
		}
		requests = append(requests, req)
		contents = append(contents, data)
		targets = append(targets, dst)
	}
	ids, err := reg.submit(conn, requests)
	if err != nil || len(ids) != len(requests) {
		t.Fatalf("submit: %v %v", ids, err)
	}
	for i, job := range waitForTasks(t, &reg) {
		if job.ID != ids[i] || job.State != "completed" || job.TransferredBytes != uint64(len(contents[i])) || job.TotalBytes != job.TransferredBytes {
			t.Fatalf("bad result %+v", job)
		}
		got, err := os.ReadFile(targets[i])
		if err != nil || !bytes.Equal(got, contents[i]) {
			t.Fatalf("bad destination %d: %v", i, err)
		}
		if _, err := reg.action(job.ID, "forget"); err != nil {
			t.Fatal(err)
		}
	}
	if len(reg.list()) != 0 {
		t.Fatal("history not cleared")
	}
}

func TestIsolation(t *testing.T) {
	gate := &gatedConn{reached: make(chan struct{}, 1), release: make(chan struct{})}
	conn := testConnection(t, gate)
	t.Cleanup(func() {
		select {
		case <-gate.release:
		default:
			close(gate.release)
		}
	})
	dir := t.TempDir()
	src := filepath.Join(dir, "input")
	if err := os.WriteFile(src, bytes.Repeat([]byte("data"), 100000), 0600); err != nil {
		t.Fatal(err)
	}
	var reg taskRegistry
	first := transferRequest{"upload", src, filepath.Join(dir, "first")}
	second := transferRequest{"upload", src, filepath.Join(dir, "second")}
	ids, err := reg.submit(conn, []transferRequest{first, second})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-gate.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("no transfer started")
	}
	// Cancel whichever upload is writing. Both are bound to the same SFTP client.
	target := 0
	if _, err := os.Stat(first.Remote); os.IsNotExist(err) {
		target = 1
	}
	if _, err := reg.action(ids[target], "forget"); err == nil {
		t.Fatal("forgot active task")
	}
	snap, err := reg.action(ids[target], "cancel")
	if err != nil || snap.State != "cancelling" {
		t.Fatalf("cancel: %+v %v", snap, err)
	}
	close(gate.release)
	result := waitForTasks(t, &reg)
	if result[target].State != "cancelled" || result[1-target].State != "completed" {
		t.Fatalf("%+v", result)
	}
	if _, err := os.Stat(snap.Remote); !os.IsNotExist(err) {
		t.Fatal("partial file left behind")
	}
}

func TestBatchValidationAndDirectory(t *testing.T) {
	conn := testConnection(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "数据"), []byte("dir"), 0600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "out")
	globalSftpConn = conn
	defer func() { globalSftpConn = nil }()
	req := transferRequest{"download", dst, src}
	for _, raw := range []string{"[]", "null", "[{}]", "[] []", `[{"unknown":true}]`} {
		if _, err := submitJSON([]byte(raw)); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
	invalid, _ := json.Marshal([]transferRequest{req, {}})
	if _, err := submitJSON(invalid); err == nil || len(tasks.list()) != 0 {
		t.Fatal("invalid batch partially submitted")
	}
	raw, _ := json.Marshal([]transferRequest{req, req})
	ids, err := submitJSON(raw)
	if err != nil {
		t.Fatal(err)
	}
	states := map[string]int{}
	for _, item := range waitForTasks(t, &tasks) {
		states[item.State]++
	}
	if states["completed"] != 1 || states["failed"] != 1 {
		t.Fatal(states)
	}
	for _, id := range ids {
		tasks.action(id, "forget")
	}
	got, err := os.ReadFile(filepath.Join(dst, "数据"))
	if err != nil || string(got) != "dir" {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "empty")); err != nil {
		t.Fatal(err)
	}
	var reg taskRegistry
	if _, err := reg.submit(conn, []transferRequest{{"upload", filepath.Join(src, "数据"), filepath.Join(src, "数据")}}); err != nil {
		t.Fatal(err)
	}
	if waitForTasks(t, &reg)[0].State != "failed" {
		t.Fatal("overwrote destination")
	}
	got, err = os.ReadFile(filepath.Join(src, "数据"))
	if err != nil || string(got) != "dir" {
		t.Fatal("existing file changed")
	}
}
