package mq

import (
	"errors"
	"testing"
	"time"
)

// TestSignalFatal_DeliversOnce: a connection loss must be reported so the
// owner can exit non-zero and let systemd restart the service (P0-4).
func TestSignalFatal_DeliversOnce(t *testing.T) {
	r := &RabbitMQ{fatalCh: make(chan error, 1)}
	r.signalFatal(errors.New("connection closed"))
	r.signalFatal(errors.New("another failure"))

	select {
	case err := <-r.Fatal():
		if err == nil || err.Error() != "connection closed" {
			t.Errorf("first fatal = %v, want connection closed", err)
		}
	case <-time.After(time.Second):
		t.Fatal("fatal signal not delivered")
	}
	select {
	case err := <-r.Fatal():
		t.Errorf("unexpected second fatal: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestSignalFatal_IgnoresAfterClose: an intentional Close() must not kill
// the process during graceful shutdown.
func TestSignalFatal_IgnoresAfterClose(t *testing.T) {
	r := &RabbitMQ{fatalCh: make(chan error, 1)}
	r.Close() // sets closing; conn/channel nil is fine
	r.signalFatal(errors.New("channel closed by shutdown"))

	select {
	case err := <-r.Fatal():
		t.Errorf("fatal after intentional Close: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

// TestSignalFatal_NilErrorIgnored guards against an accidental nil event
// being treated as a fatal signal (would produce a confusing log.Fatalf).
func TestSignalFatal_NilErrorIgnored(t *testing.T) {
	r := &RabbitMQ{fatalCh: make(chan error, 1)}
	r.signalFatal(nil)
	select {
	case err := <-r.Fatal():
		t.Errorf("nil error delivered as fatal: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}
