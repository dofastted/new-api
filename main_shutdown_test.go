package main

import (
	"context"
	"errors"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type shutdownTestListener struct {
	net.Listener
	closed chan struct{}
}

func (listener *shutdownTestListener) Close() error {
	err := listener.Listener.Close()
	select {
	case <-listener.closed:
	default:
		close(listener.closed)
	}
	return err
}

func TestRequestTrackerRejectsNewRequestsAfterDrainBegins(t *testing.T) {
	tracker := newRequestTracker()
	require.True(t, tracker.enter())
	tracker.beginDrain()

	drainDone := make(chan struct{})
	go func() {
		tracker.beginDrainAndWait()
		close(drainDone)
	}()

	assert.False(t, tracker.enter())
	select {
	case <-drainDone:
		assert.Fail(t, "drain completed while an active request was still running")
	case <-time.After(50 * time.Millisecond):
	}

	tracker.leave()
	select {
	case <-drainDone:
	case <-time.After(time.Second):
		require.FailNow(t, "drain did not complete after the active request finished")
	}
}

func TestStopDrainsRequestsBeforeBillingFlush(t *testing.T) {
	for _, testCase := range []struct {
		name  string
		stall bool
	}{
		{name: "finishing"},
		{name: "stalled", stall: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = listener.Close() })
			testListener := &shutdownTestListener{Listener: listener, closed: make(chan struct{})}
			requestContext, cancelRequests := context.WithCancel(context.Background())
			t.Cleanup(cancelRequests)

			tracker := newRequestTracker()
			requestStarted := make(chan struct{})
			settled := make(chan bool, 1)
			flushed := make(chan bool, 1)
			handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if !tracker.enter() {
					writer.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				defer tracker.leave()
				close(requestStarted)
				if testCase.stall {
					<-request.Context().Done()
				} else {
					<-testListener.closed
				}
				settled <- request.Context().Err() != nil
				writer.WriteHeader(http.StatusNoContent)
			})
			httpServer := &http.Server{
				Handler: handler,
				BaseContext: func(net.Listener) context.Context {
					return requestContext
				},
			}
			serverDone := make(chan error, 1)
			go func() { serverDone <- httpServer.Serve(testListener) }()

			responseDone := make(chan error, 1)
			go func() {
				response, requestErr := http.Get("http://" + listener.Addr().String())
				if response != nil {
					_ = response.Body.Close()
				}
				responseDone <- requestErr
			}()
			select {
			case <-requestStarted:
			case <-time.After(time.Second):
				require.FailNow(t, "request did not enter the tracker")
			}

			flush := func() error {
				select {
				case canceled := <-settled:
					flushed <- canceled == testCase.stall
					return nil
				case <-time.After(time.Second):
					return assert.AnError
				}
			}
			shutdownErr := serveUntilStopped(httpServer, cancelRequests, tracker, 20*time.Millisecond, time.Second, flush)
			require.NoError(t, shutdownErr)
			require.True(t, <-flushed)
			require.NoError(t, <-responseDone)
			require.ErrorIs(t, <-serverDone, http.ErrServerClosed)
		})
	}
}

func TestOrdinaryRestartCancelsStalledUpstreamBeforeBillingFlush(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	testListener := &shutdownTestListener{Listener: listener, closed: make(chan struct{})}
	requestContext, cancelRequests := context.WithCancel(context.Background())
	t.Cleanup(cancelRequests)

	tracker := newRequestTracker()
	requestStarted := make(chan struct{})
	refundCompleted := make(chan struct{})
	handler := http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if !tracker.enter() {
			writer.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		defer tracker.leave()
		close(requestStarted)
		<-request.Context().Done()
		close(refundCompleted)
		writer.WriteHeader(http.StatusNoContent)
	})
	httpServer := &http.Server{
		Handler: handler,
		BaseContext: func(net.Listener) context.Context {
			return requestContext
		},
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- httpServer.Serve(testListener) }()
	responseDone := make(chan error, 1)
	go func() {
		response, requestErr := http.Get("http://" + listener.Addr().String())
		if response != nil {
			_ = response.Body.Close()
		}
		responseDone <- requestErr
	}()
	select {
	case <-requestStarted:
	case <-time.After(time.Second):
		require.FailNow(t, "stalled request did not enter the tracker")
	}

	flush := func() error {
		select {
		case <-refundCompleted:
			return nil
		case <-time.After(time.Second):
			return errors.New("pre-consume refund did not complete")
		}
	}
	shutdownErr := serveUntilStopped(httpServer, cancelRequests, tracker, 20*time.Millisecond, time.Second, flush)
	require.NoError(t, shutdownErr)
	require.NoError(t, <-responseDone)
	require.ErrorIs(t, <-serverDone, http.ErrServerClosed)
}

func TestShutdownDurationsUseTheShortDefault(t *testing.T) {
	t.Setenv("SHUTDOWN_TIMEOUT_SECONDS", "")
	t.Setenv("SHUTDOWN_CANCEL_AFTER_SECONDS", "")
	cancelAfter, total := shutdownDurations()
	assert.Equal(t, 4*time.Second, cancelAfter)
	assert.Equal(t, 9*time.Second, total)
}

func TestShutdownRetriesFlushBeforeTheDeadline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	attempts := 0
	err := flushUntilDeadline(ctx, func() error {
		attempts++
		if attempts == 1 {
			return errors.New("temporary batch failure")
		}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)
}
