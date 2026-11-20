// Command tailnet-ingress relays TCP connections from systemd-passed listening
// sockets to the gateway and names each client in a PROXY protocol v1 header.
//
// It replaces systemd-socket-proxyd in front of a loopback-only gateway, which
// otherwise sees every client as the relay's loopback address. The gateway
// honours the header only from addresses in its trusted-proxies setting, so
// the relay connects from a dedicated source address (--source) that nothing
// else uses.
//
// Usage (as the ExecStart of a socket-activated service):
//
//	tailnet-ingress --target 127.0.0.1:18317 --source 127.0.0.2
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/proxyproto"
)

// listenFDsStart is the first file descriptor systemd passes (SD_LISTEN_FDS_START).
const listenFDsStart = 3

func main() {
	target := flag.String("target", "127.0.0.1:18317", "gateway address to relay to")
	source := flag.String("source", "", "local IP address to connect from (the gateway's trusted proxy)")
	flag.Parse()
	if err := run(*target, *source); err != nil {
		fmt.Fprintln(os.Stderr, "tailnet-ingress:", err)
		os.Exit(1)
	}
}

func run(target, source string) error {
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	if source != "" {
		ip := net.ParseIP(source)
		if ip == nil {
			return fmt.Errorf("invalid --source %q", source)
		}
		dialer.LocalAddr = &net.TCPAddr{IP: ip}
	}
	listeners, err := systemdListeners()
	if err != nil {
		return err
	}
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	errs := make(chan error, len(listeners))
	for _, listener := range listeners {
		go func(listener net.Listener) {
			errs <- serve(listener, dialer, target)
		}(listener)
	}
	select {
	case <-signals:
		// Like systemd-socket-proxyd, stop at once; clients reconnect.
		return nil
	case err = <-errs:
		return err
	}
}

// systemdListeners returns the listening sockets passed through socket
// activation (LISTEN_PID and LISTEN_FDS).
func systemdListeners() ([]net.Listener, error) {
	pid, errPID := strconv.Atoi(os.Getenv("LISTEN_PID"))
	count, errCount := strconv.Atoi(os.Getenv("LISTEN_FDS"))
	if errPID != nil || errCount != nil || pid != os.Getpid() || count < 1 {
		return nil, errors.New("no listening sockets passed by systemd socket activation")
	}
	listeners := make([]net.Listener, 0, count)
	for fd := listenFDsStart; fd < listenFDsStart+count; fd++ {
		file := os.NewFile(uintptr(fd), "LISTEN_FD_"+strconv.Itoa(fd))
		listener, err := net.FileListener(file)
		_ = file.Close()
		if err != nil {
			return nil, fmt.Errorf("socket %d is not a listening stream socket: %w", fd, err)
		}
		listeners = append(listeners, listener)
	}
	return listeners, nil
}

type dialFunc interface {
	Dial(network, address string) (net.Conn, error)
}

func serve(listener net.Listener, dialer dialFunc, target string) error {
	for {
		client, err := listener.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return err
			}
			// For example out of file descriptors: back off and keep serving.
			fmt.Fprintln(os.Stderr, "tailnet-ingress: accept:", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		go relay(client, dialer, target)
	}
}

// relay connects one client to the gateway. The header goes first, then bytes
// flow both ways until the gateway closes or both directions finish. There
// are no timeouts once connected, as with the relay it replaces.
func relay(client net.Conn, dialer dialFunc, target string) {
	defer func() { _ = client.Close() }()
	backend, err := dialer.Dial("tcp", target)
	if err != nil {
		fmt.Fprintln(os.Stderr, "tailnet-ingress: gateway unreachable:", err)
		return
	}
	defer func() { _ = backend.Close() }()
	if _, err = backend.Write(proxyproto.Header(client.RemoteAddr(), client.LocalAddr())); err != nil {
		return
	}
	var once sync.Once
	done := make(chan struct{})
	finish := func() { once.Do(func() { close(done) }) }
	go func() {
		// Client finished sending: pass the half-close on and keep reading
		// the gateway's reply.
		_, _ = io.Copy(backend, client)
		if closer, ok := backend.(interface{ CloseWrite() error }); ok {
			_ = closer.CloseWrite()
		} else {
			finish()
		}
	}()
	go func() {
		// Gateway finished: nothing more can be useful, close both sides.
		_, _ = io.Copy(client, backend)
		finish()
	}()
	<-done
}
