package manager

import (
	"context"
	"log/slog"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

// LogLevelCheck is how often a manager checks whether it logs at debug level.
const LogLevelCheck = 10 * time.Second

// LogLevel keeps the manager's log level at debug while the Appliance asks for it, and at info otherwise. It runs on
// every manager, so that the managers that do not lead follow too.
type LogLevel struct {
	Reader client.Reader
	Level  *slog.LevelVar
	Log    *slog.Logger
	// Now defaults to time.Now.
	Now func() time.Time

	// until is when the debug level ends; zero at the normal level.
	until time.Time
}

// Run sets the level at once, after every check and when the debug time ends, until ctx ends.
func (l *LogLevel) Run(ctx context.Context) error {
	if l.Now == nil {
		l.Now = time.Now
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-timer.C:
		}
		l.check(ctx)
		timer.Reset(l.wait())
	}
}

// wait is the time until the next check: LogLevelCheck, or less when the debug time ends sooner.
func (l *LogLevel) wait() time.Duration {
	if l.until.IsZero() {
		return LogLevelCheck
	}
	return max(0, min(LogLevelCheck, l.until.Sub(l.Now())))
}

// check sets the level the Appliance asks for. A failed read keeps the level, but never past the end of the debug
// time.
func (l *LogLevel) check(ctx context.Context) {
	a := &v1alpha1.Appliance{}
	err := l.Reader.Get(ctx, client.ObjectKey{Name: v1alpha1.ApplianceName}, a)
	if err != nil && !apierrors.IsNotFound(err) {
		l.Log.Debug("could not read the Appliance for the log level", "error", err)
		if !l.until.IsZero() && !l.until.After(l.Now()) {
			l.set(slog.LevelInfo, time.Time{})
		}
		return
	}
	level, until := slog.LevelInfo, time.Time{}
	if err == nil {
		for _, d := range a.Spec.ActiveDebug(l.Now()) {
			if d.Component == v1alpha1.DebugManager {
				level, until = slog.LevelDebug, d.Until.Time
			}
		}
	}
	l.set(level, until)
}

// set sets the level, debug until until, and logs a change.
func (l *LogLevel) set(level slog.Level, until time.Time) {
	l.until = until
	if level != l.Level.Level() {
		l.Level.Set(level)
		l.Log.Info("manager log level changed", "level", level.String())
	}
}
