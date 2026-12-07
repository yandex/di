//go:build unix

package di_test

import (
	"context"
	"errors"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.yandex/di"
)

func TestRunStopsOnSIGTERM(t *testing.T) {
	started := make(chan struct{})
	s := di.New()
	s.Value(&DB{}).Eager().OnStart(func(context.Context, *DB) error { close(started); return nil })
	done := make(chan error, 1)
	go func() { done <- s.Run(t.Context()) }()
	<-started // the handler is registered before Start, so the signal is safe to send now
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return on SIGTERM")
	}
}

// A second signal during the start cancels it, as one during the stop does,
// so a start hook waiting on its context cannot keep the process alive.
// (pre-1.0 review)
func TestRunSecondSignalEndsTheStart(t *testing.T) {
	ctx, release := context.WithCancel(t.Context())
	defer release()
	entered := make(chan struct{})
	s := di.New()
	s.Value(&DB{}).Eager().OnStart(func(ctx context.Context, _ *DB) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	})
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx, di.StartTimeout(0)) }()
	<-entered
	for range 2 {
		if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Run: %v, want the cancelled start", err)
		}
	case <-time.After(5 * time.Second):
		release()
		t.Fatalf("two signals during the start did not end Run; cancelling its context did: %v", <-done)
	}
}
