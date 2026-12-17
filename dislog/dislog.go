// Package dislog logs a di.Scope's lifecycle events through log/slog.
//
// [New] turns a *slog.Logger into the function [di.Scope.Observe] takes:
//
//	app.Observe(dislog.New(slog.Default()))
//
// It imports nothing outside the standard library, so any slog handler will
// do. Events arrive on the goroutine that did the work, one per constructor
// and per hook, so a slow handler slows the application down; a *slog.Logger
// is safe to share, and events do arrive from several goroutines at once.
package dislog

import (
	"cmp"
	"context"
	"log/slog"

	"golang.yandex/di"
)

// New returns a function for [di.Scope.Observe] that logs each event
// through l. The message is the event's kind, "build", "start", "drain",
// "stop" or "shutdown", and the attributes are the service, its scope, the
// module it was registered from when there is one, and how long the step took.
//
// A service is named the way it is written in Go, "service=*mail.Mailer",
// with the import path alongside as "pkg=github.com/acme/app/internal/mail".
// The two are [di.Event.Name] and [di.Event.Package], so nothing is parsed; a
// key whose type is unnamed reports no package.
//
// An event carrying an error is logged at [slog.LevelError] with an "err"
// attribute and the registration site; anything else at [slog.LevelInfo], or
// the level [Level] sets. Pass [Site] to log the site every time.
func New(l *slog.Logger, opts ...Option) func(di.Event) {
	cfg := options{level: slog.LevelInfo}
	for _, o := range opts {
		o(&cfg)
	}
	return func(ev di.Event) {
		level := cfg.level
		if ev.Err != nil {
			level = slog.LevelError
		}
		if !l.Enabled(context.Background(), level) {
			return
		}
		attrs := make([]slog.Attr, 0, 7)
		if ev.Service != "" { // a shutdown names no service
			attrs = append(attrs, slog.String("service", cmp.Or(ev.Name, ev.Service)))
			if ev.Package != "" {
				attrs = append(attrs, slog.String("pkg", ev.Package))
			}
		}
		attrs = append(attrs, slog.String("scope", ev.Scope))
		if ev.Module != "" {
			attrs = append(attrs, slog.String("module", ev.Module))
		}
		if ev.Kind != di.EventShutdown {
			attrs = append(attrs, slog.Duration("duration", ev.Duration))
		}
		if ev.Site != "" && (cfg.site || ev.Err != nil) {
			attrs = append(attrs, slog.String("site", ev.Site))
		}
		if ev.Err != nil {
			attrs = append(attrs, slog.Any("err", ev.Err))
		}
		l.LogAttrs(context.Background(), level, string(ev.Kind), attrs...)
	}
}

// Option configures the observer New returns.
type Option func(*options)

type options struct {
	level slog.Level
	site  bool
}

// Level sets the level an event that succeeded is logged at; [slog.LevelDebug]
// is the usual choice once an application is wired. A failure is logged at
// [slog.LevelError] whatever this says.
func Level(lv slog.Level) Option { return func(o *options) { o.level = lv } }

// Site includes the registration site, the file:line the service was
// registered at, on every event rather than only on the ones that failed.
func Site() Option { return func(o *options) { o.site = true } }
