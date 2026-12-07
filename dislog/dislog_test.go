package dislog_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.yandex/di"
	"golang.yandex/di/dislog"
)

// logger writes text lines into buf with the parts that move -- the
// timestamp, the measured duration and the absolute path of a site --
// replaced, so a line can be compared as a string.
func logger(buf *bytes.Buffer, level slog.Level) *slog.Logger {
	h := slog.NewTextHandler(buf, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			switch a.Key {
			case slog.TimeKey:
				return slog.Attr{}
			case "duration":
				return slog.String("duration", "1ms")
			case "site":
				return slog.String("site", filepath.Base(a.Value.String()))
			}
			return a
		},
	})
	return slog.New(h)
}

func lines(buf *bytes.Buffer) []string {
	return strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
}

type DB struct{}

func TestNewEventShapes(t *testing.T) {
	site := "/home/dev/app/wire.go:12"
	for _, tc := range []struct {
		name string
		ev   di.Event
		opts []dislog.Option
		want string
	}{
		{
			name: "the import path is a separate attribute",
			ev:   di.Event{Kind: di.EventBuild, Service: "*github.com/acme/app/internal/mail.Mailer", Name: "*mail.Mailer", Package: "github.com/acme/app/internal/mail", Scope: "root", Duration: time.Millisecond},
			want: `level=INFO msg=build service=*mail.Mailer pkg=github.com/acme/app/internal/mail scope=root duration=1ms`,
		},
		{
			name: "an event without a Name is logged by its Service",
			ev:   di.Event{Kind: di.EventBuild, Service: "*app.DB", Scope: "root", Duration: time.Millisecond},
			want: `level=INFO msg=build service=*app.DB scope=root duration=1ms`,
		},
		{
			name: "a key with no package keeps its whole name and gets no pkg",
			ev:   di.Event{Kind: di.EventBuild, Service: "[]uint8", Name: "[]uint8", Scope: "root", Duration: time.Millisecond},
			want: `level=INFO msg=build service=[]uint8 scope=root duration=1ms`,
		},
		{
			name: "a build names the service, its scope and how long it took",
			ev:   di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root", Site: site, Duration: time.Millisecond},
			want: `level=INFO msg=build service=*app.DB scope=root duration=1ms`,
		},
		{
			name: "a module is named when the registration carried one",
			ev:   di.Event{Kind: di.EventStart, Service: "*app.DB", Name: "*app.DB", Scope: "root", Module: "app.Storage", Site: site, Duration: time.Millisecond},
			want: `level=INFO msg=start service=*app.DB scope=root module=app.Storage duration=1ms`,
		},
		{
			name: "a failure is an error, with the site to read it at",
			ev:   di.Event{Kind: di.EventStop, Service: "*app.DB", Name: "*app.DB", Scope: "root", Site: site, Duration: time.Millisecond, Err: errors.New("boom")},
			want: `level=ERROR msg=stop service=*app.DB scope=root duration=1ms site=wire.go:12 err=boom`,
		},
		{
			name: "a shutdown names no service and took no time",
			ev:   di.Event{Kind: di.EventShutdown, Scope: "root"},
			want: `level=INFO msg=shutdown scope=root`,
		},
		{
			name: "a shutdown with a cause is an error",
			ev:   di.Event{Kind: di.EventShutdown, Scope: "root", Err: errors.New("serve: closed")},
			want: `level=ERROR msg=shutdown scope=root err="serve: closed"`,
		},
		{
			name: "Site logs it on a step that succeeded too",
			ev:   di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root", Site: site, Duration: time.Millisecond},
			opts: []dislog.Option{dislog.Site()},
			want: `level=INFO msg=build service=*app.DB scope=root duration=1ms site=wire.go:12`,
		},
		{
			name: "Level moves a step that succeeded",
			ev:   di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root", Site: site, Duration: time.Millisecond},
			opts: []dislog.Option{dislog.Level(slog.LevelDebug)},
			want: `level=DEBUG msg=build service=*app.DB scope=root duration=1ms`,
		},
		{
			name: "Level does not move a failure",
			ev:   di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root", Site: site, Duration: time.Millisecond, Err: errors.New("boom")},
			opts: []dislog.Option{dislog.Level(slog.LevelDebug)},
			want: `level=ERROR msg=build service=*app.DB scope=root duration=1ms site=wire.go:12 err=boom`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var buf bytes.Buffer
			dislog.New(logger(&buf, slog.LevelDebug), tc.opts...)(tc.ev)
			if got := strings.TrimSuffix(buf.String(), "\n"); got != tc.want {
				t.Errorf("\n got %s\nwant %s", got, tc.want)
			}
		})
	}
}

// A level the handler discards costs nothing beyond the check: the event is
// not formatted, and a failure still gets through.
func TestNewRespectsTheHandlerLevel(t *testing.T) {
	var buf bytes.Buffer
	obs := dislog.New(logger(&buf, slog.LevelInfo), dislog.Level(slog.LevelDebug))
	obs(di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root"})
	if buf.Len() != 0 {
		t.Fatalf("want nothing logged, got %s", buf.String())
	}
	obs(di.Event{Kind: di.EventBuild, Service: "*app.DB", Name: "*app.DB", Scope: "root", Err: errors.New("boom")})
	if !strings.Contains(buf.String(), "level=ERROR") {
		t.Fatalf("want the failure logged, got %q", buf.String())
	}
}

// The observer is registered on a real scope, so what it logs is what the
// container emits, in the order the container emits it.
func TestNewOnARunningScope(t *testing.T) {
	var buf bytes.Buffer
	app := di.New()
	app.Observe(dislog.New(logger(&buf, slog.LevelDebug)))
	app.Wire[*DB](func() *DB { return &DB{} }).
		Eager().
		OnStart(func(context.Context, *DB) error { return nil }).
		OnStop(func(context.Context, *DB) error { return nil })

	ctx := t.Context()
	if err := app.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if err := app.Stop(ctx); err != nil {
		t.Fatal(err)
	}

	// The import path is lifted out of the name, so the service reads the way
	// it is written in Go.
	const svc = "service=*dislog_test.DB pkg=golang.yandex/di/dislog_test"
	want := []string{
		`level=INFO msg=build ` + svc + ` scope=root duration=1ms`,
		`level=INFO msg=start ` + svc + ` scope=root duration=1ms`,
		`level=INFO msg=stop ` + svc + ` scope=root duration=1ms`,
	}
	if got := lines(&buf); !slices.Equal(got, want) {
		t.Errorf("\n got %q\nwant %q", got, want)
	}
}

// A child scope's events reach an observer registered on the parent, and name
// the scope they happened in.
func TestNewSeesChildScopes(t *testing.T) {
	var buf bytes.Buffer
	app := di.New()
	app.Observe(dislog.New(logger(&buf, slog.LevelDebug)))
	app.Wire[*DB](func() *DB { return &DB{} }).Scoped()

	req := app.Child("request")
	req.Get[*DB]()
	if err := req.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{"msg=build", "scope=request"} {
		if !strings.Contains(buf.String(), want) {
			t.Errorf("want %s in %q", want, buf.String())
		}
	}
}

// A service is logged as Go spells it, whatever its import path looks like:
// a major-version suffix is not the package's name. (pre-1.0 review)
func TestNewNamesAServiceAsGoSpellsIt(t *testing.T) {
	var buf bytes.Buffer
	app := di.New()
	app.Observe(dislog.New(logger(&buf, slog.LevelDebug)))
	app.Provide(func(*di.Scope) *rand.Rand { return rand.New(rand.NewPCG(1, 2)) })
	app.Get[*rand.Rand]()
	if want := "service=*rand.Rand pkg=math/rand/v2 "; !strings.Contains(buf.String(), want) {
		t.Errorf("want %q in %q", want, buf.String())
	}
}
