package config

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"
)

func TestNewHTTPServer_Timeouts(t *testing.T) {
	srv := NewHTTPServer("8080", http.NewServeMux())
	if srv.Addr != ":8080" {
		t.Errorf("Addr = %q, want :8080", srv.Addr)
	}
	if srv.ReadHeaderTimeout != 5*time.Second ||
		srv.ReadTimeout != 30*time.Second ||
		srv.WriteTimeout != 60*time.Second ||
		srv.IdleTimeout != 120*time.Second {
		t.Fatalf("missing HTTP timeouts: %+v", srv)
	}
}

func TestRunHTTPServer_GracefulShutdownOnCancel(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve port: %v", err)
	}
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	srv := NewHTTPServer(port, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ctx, cancel := context.WithCancel(context.Background())
	cleaned := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunHTTPServer(ctx, srv, func() { close(cleaned) })
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		conn, dialErr := net.DialTimeout("tcp", "127.0.0.1:"+port, 100*time.Millisecond)
		if dialErr == nil {
			conn.Close()
			break
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("server never started: %v", dialErr)
		}
		time.Sleep(20 * time.Millisecond)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("RunHTTPServer returned error: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunHTTPServer did not stop after cancellation")
	}
	select {
	case <-cleaned:
	case <-time.After(time.Second):
		t.Fatal("cleanup was not called on shutdown")
	}
}
