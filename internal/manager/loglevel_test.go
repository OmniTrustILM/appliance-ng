package manager

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/OmniTrustILM/appliance-ng/api/v1alpha1"
)

func logLevelClient(t *testing.T, objs ...client.Object) client.WithWatch {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := v1alpha1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	return fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

func TestLogLevelFollowsTheAppliance(t *testing.T) {
	now := time.Now()
	a := &v1alpha1.Appliance{ObjectMeta: metav1.ObjectMeta{Name: v1alpha1.ApplianceName}}
	a.Spec.SetDebug(v1alpha1.DebugManager, now.Add(time.Hour))
	var logs bytes.Buffer
	l := &LogLevel{Reader: logLevelClient(t, a), Level: &slog.LevelVar{}, Log: slog.New(slog.NewTextHandler(&logs, nil)),
		Now: func() time.Time { return now }}

	l.check(context.Background())
	if l.Level.Level() != slog.LevelDebug || !strings.Contains(logs.String(), "level=DEBUG") || l.wait() != LogLevelCheck {
		t.Fatalf("level %v, log %q; want debug and the change logged", l.Level.Level(), logs.String())
	}
	l.Now = func() time.Time { return now.Add(2 * time.Hour) }
	l.check(context.Background())
	if l.Level.Level() != slog.LevelInfo {
		t.Errorf("level %v after the debug ended, want info", l.Level.Level())
	}
}

func TestLogLevelWithoutAnAppliance(t *testing.T) {
	l := &LogLevel{Reader: logLevelClient(t), Level: &slog.LevelVar{}, Log: slog.New(slog.DiscardHandler), Now: time.Now}
	l.Level.Set(slog.LevelDebug)
	l.check(context.Background())
	if l.Level.Level() != slog.LevelInfo {
		t.Errorf("level %v without an Appliance, want info", l.Level.Level())
	}
}

func TestLogLevelKeptOnAFailedRead(t *testing.T) {
	c := interceptor.NewClient(logLevelClient(t), interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return errors.New("cache not synced")
		},
	})
	l := &LogLevel{Reader: c, Level: &slog.LevelVar{}, Log: slog.New(slog.DiscardHandler), Now: time.Now}
	now := time.Now()
	l.Now = func() time.Time { return now }
	l.Level.Set(slog.LevelDebug)
	l.until = now.Add(time.Minute)
	l.check(context.Background())
	if l.Level.Level() != slog.LevelDebug {
		t.Errorf("level %v after a failed read, want it kept", l.Level.Level())
	}
	l.Now = func() time.Time { return now.Add(time.Minute) }
	l.check(context.Background())
	if l.Level.Level() != slog.LevelInfo {
		t.Errorf("level %v after a failed read past the debug time, want info", l.Level.Level())
	}
}

func TestLogLevelWaitsUntilTheDebugTimeEnds(t *testing.T) {
	now := time.Now()
	l := &LogLevel{Now: func() time.Time { return now }}
	if got := l.wait(); got != LogLevelCheck {
		t.Errorf("wait at the normal level = %v, want %v", got, LogLevelCheck)
	}
	l.until = now.Add(3 * time.Second)
	if got := l.wait(); got != 3*time.Second {
		t.Errorf("wait = %v, want until the debug time ends", got)
	}
	l.until = now.Add(-time.Second)
	if got := l.wait(); got != 0 {
		t.Errorf("wait = %v past the end, want 0", got)
	}
}

func TestLogLevelRunStopsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l := &LogLevel{Reader: logLevelClient(t), Level: &slog.LevelVar{}, Log: slog.New(slog.DiscardHandler)}
	if err := l.Run(ctx); err != nil {
		t.Fatal(err)
	}
}
