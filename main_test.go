package main

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

type drainListener struct {
	net.Listener
	closed chan struct{}
}

func (l *drainListener) Close() error {
	err := l.Listener.Close()
	close(l.closed)
	return err
}

func TestStopDrainsRequestsBeforeBillingFlush(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stall bool
	}{
		{"finishing", false}, {"stalled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "localhost:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			ln := &drainListener{listener, make(chan struct{})}
			stop, terminate := context.WithCancel(t.Context())
			defer terminate()
			settled := make(chan bool, 1)
			flushed := make(chan bool, 1)
			flush := func() {
				select {
				case cancelled := <-settled:
					flushed <- cancelled == tc.stall
				default:
					flushed <- false
				}
			}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				terminate()
				if tc.stall {
					<-r.Context().Done()
				} else {
					// The server must stop accepting connections before this request finishes.
					select {
					case <-ln.closed:
					case <-r.Context().Done():
					}
				}
				settled <- r.Context().Err() != nil
			})
			grace := time.Second
			if tc.stall {
				grace = 20 * time.Millisecond
			}
			result := make(chan error, 1)
			go func() { result <- serveUntilStopped(stop, ln, handler, grace, 3*time.Second, flush) }()
			client := http.Client{Timeout: 4 * time.Second}
			resp, err := client.Get("http://" + listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if err := <-result; err != nil {
				t.Fatal(err)
			}
			select {
			case ok := <-flushed:
				if !ok {
					t.Fatal("flush preceded settlement or request cancelled outside grace policy")
				}
			default:
				t.Fatal("shutdown returned without flushing")
			}
		})
	}
}
