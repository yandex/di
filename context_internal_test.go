package di

import (
	"context"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// Exercise Run's two contexts on the bubble's clock, without OS signals.
func TestStartupDeadlineReachesDynamicWork(t *testing.T) {
	for _, step := range []string{"constructor", "hook", "wait"} {
		t.Run(step, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s := New()
				release := make(chan struct{})
				phase, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				wait := func(ctx context.Context) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(time.Hour):
						return errors.New("lost startup deadline")
					}
				}
				s.Value(true).Eager().OnStart(func(ctx context.Context, _ bool) error {
					_, err := s.ResolveContext[int](ctx)
					return err
				})
				s.WireContext[int](func(ctx context.Context) (int, error) {
					switch step {
					case "constructor":
						return 0, wait(ctx)
					case "wait":
						<-release
					}
					return 1, nil
				}).OnStart(func(ctx context.Context, _ int) error { return wait(ctx) })
				if step == "wait" {
					go func() {
						if _, err := s.Resolve[int](); !errors.Is(err, ErrStopped) {
							t.Errorf("late build: %v", err)
						}
					}()
					synctest.Wait()
				}

				err := s.start(t.Context(), phase, func() error { return s.Stop(t.Context()) })
				if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "starting bool") {
					t.Errorf("startup error = %v", err)
				}
				if !s.st.isStopped() || len(s.st.graph.under) != 0 {
					t.Error("rollback left the scope running or an edge in the wait graph")
				}
				close(release)
			})
		})
	}
}
