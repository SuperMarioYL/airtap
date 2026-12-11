package tunnel

import (
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// writePKI mints a CA + one leaf usable as both the client and the server cert
// (GenClientCert gives both EKUs) and writes the three PEMs into a temp dir.
func writePKI(t *testing.T) (caPath, certPath, keyPath string) {
	t.Helper()
	dir := t.TempDir()
	caCert, caKey, err := GenCA()
	if err != nil {
		t.Fatalf("GenCA: %v", err)
	}
	leafCert, leafKey, err := GenClientCert(caCert, caKey)
	if err != nil {
		t.Fatalf("GenClientCert: %v", err)
	}
	caPath = filepath.Join(dir, "ca.pem")
	certPath = filepath.Join(dir, "airtap.crt")
	keyPath = filepath.Join(dir, "airtap.key")
	for p, b := range map[string][]byte{caPath: caCert, certPath: leafCert, keyPath: leafKey} {
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatalf("write %s: %v", p, err)
		}
	}
	return caPath, certPath, keyPath
}

// fix-tunnel-handshake-has-no-deadline: DialTimeout used to bound only the TCP
// connect — tls.Conn.Handshake then ran with no deadline, so a peer that accepted
// TCP and never spoke hung `airtap run`/`connect` forever. This asserts the
// handshake is bounded by the caller's context.
func TestDialContextBoundsStalledHandshake(t *testing.T) {
	caPath, certPath, keyPath := writePKI(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		time.Sleep(2 * time.Second) // accept TCP, never speak TLS
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	if _, err := DialContext(ctx, ln.Addr().String(), caPath, certPath, keyPath); err == nil {
		t.Fatal("DialContext returned no error against a stalled handshake")
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("DialContext took %s against a stalled peer — the handshake is not bounded", elapsed)
	}
}

// Companion invariant: the setup deadline must be cleared after a successful
// handshake, or every later read/write on the live stream fails once the
// deadline passes (a quiet generation phase would be killed).
func TestDialContextClearsHandshakeDeadline(t *testing.T) {
	caPath, certPath, keyPath := writePKI(t)

	ln, err := Listen("127.0.0.1:0", caPath, certPath, keyPath)
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(conn, conn) // echo until the client closes
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	conn, err := DialContext(ctx, ln.Addr().String(), caPath, certPath, keyPath)
	if err != nil {
		t.Fatalf("DialContext: %v", err)
	}
	defer conn.Close()

	// Wait past the connection-setup deadline: a residual deadline would make
	// the following write/read fail with i/o timeout.
	time.Sleep(700 * time.Millisecond)

	if _, err := conn.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write after the setup deadline failed (%v) — the handshake deadline was not cleared", err)
	}
	got := make(chan string, 1)
	go func() {
		buf := make([]byte, 5)
		if _, err := io.ReadFull(conn, buf); err != nil {
			got <- "ERR: " + err.Error()
			return
		}
		got <- string(buf)
	}()
	select {
	case s := <-got:
		if s != "ping\n" {
			t.Fatalf("echo = %q; want %q", s, "ping\n")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read hung after a successful handshake")
	}
}
