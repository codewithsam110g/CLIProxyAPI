package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"io"
	"net"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/proxyproto"
)

// startRelay serves the relay on a loopback listener in front of backend.
func startRelay(t *testing.T, backend string) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() { _ = serve(listener, &net.Dialer{Timeout: time.Second}, backend) }()
	return listener.Addr().String()
}

// startBackend accepts one connection, reads the PROXY header and passes the
// named address and the rest of the stream to handle.
func startBackend(t *testing.T, handle func(client net.Addr, reader *bufio.Reader, conn net.Conn)) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, errAccept := listener.Accept()
		if errAccept != nil {
			return
		}
		defer conn.Close()
		reader := bufio.NewReader(conn)
		if !proxyproto.HasSignature(reader) {
			return
		}
		client, errRead := proxyproto.Read(reader)
		if errRead != nil {
			return
		}
		handle(client, reader, conn)
	}()
	return listener.Addr().String()
}

func TestRelayNamesTheClientAndPassesBothDirections(t *testing.T) {
	payload := make([]byte, 4<<20)
	_, _ = rand.Read(payload)
	backend := startBackend(t, func(client net.Addr, reader *bufio.Reader, conn net.Conn) {
		received, _ := io.ReadAll(reader) // until the client's half-close
		_, _ = conn.Write([]byte(client.String() + "\n"))
		_, _ = conn.Write(received)
	})
	relay := startRelay(t, backend)

	conn, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
	go func() {
		_, _ = conn.Write(payload)
		_ = conn.(*net.TCPConn).CloseWrite()
	}()
	reply, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	line, body, _ := bytes.Cut(reply, []byte("\n"))
	if string(line) != conn.LocalAddr().String() {
		t.Fatalf("gateway was told %q, client is %s", line, conn.LocalAddr())
	}
	if !bytes.Equal(body, payload) {
		t.Fatalf("payload changed in transit: %d bytes back, %d sent", len(body), len(payload))
	}
}

func TestRelayClosesClientWhenGatewayCloses(t *testing.T) {
	backend := startBackend(t, func(_ net.Addr, _ *bufio.Reader, conn net.Conn) {
		_, _ = conn.Write([]byte("bye"))
	})
	relay := startRelay(t, backend)
	conn, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	// The client never closes its side; the relay must still end the session.
	reply, err := io.ReadAll(conn)
	if err != nil || string(reply) != "bye" {
		t.Fatalf("reply %q, err %v", reply, err)
	}
}

func TestRelayDropsClientWhenGatewayIsDown(t *testing.T) {
	closed, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	target := closed.Addr().String()
	_ = closed.Close()
	relay := startRelay(t, target)
	conn, err := net.Dial("tcp", relay)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if reply, _ := io.ReadAll(conn); len(reply) != 0 {
		t.Fatalf("unexpected reply %q", reply)
	}
}

func TestSystemdListenersRequiresActivation(t *testing.T) {
	t.Setenv("LISTEN_PID", "1")
	t.Setenv("LISTEN_FDS", "2")
	if _, err := systemdListeners(); err == nil {
		t.Fatal("accepted sockets passed to another process")
	}
}
