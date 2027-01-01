package notifier

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/fiztoz/uptime-phoenix/internal/core/ports"
)

// A mail server that accepts the connection and stays silent must not hold the
// sender for longer than its context allows.
func TestTransactionalSMTP_SilentServerDoesNotHoldTheSender(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	host, port := "127.0.0.1", listener.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	result := make(chan error, 1)
	go func() {
		result <- NewTransactionalSMTP().Send(ctx, map[string]any{"host": host, "port": port, "from": "a@example.com", "tls": false},
			ports.EmailMessage{To: "b@example.com", Subject: "subject", TextBody: "text"})
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("a mail without an answer was reported as sent")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sender still waits")
	}
}
