package notify_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/AttODao/ace-lab/internal/config"
	"github.com/AttODao/ace-lab/internal/notify"
)

type stubNamedSink struct {
	name string
}

func (s stubNamedSink) Name() string                                           { return s.name }
func (s stubNamedSink) Deliver(_ context.Context, _ notify.Notification) error { return nil }
func (s stubNamedSink) Resolve(_ context.Context, _ string) error              { return nil }

func TestSinkRegistryBuildAndValidation(t *testing.T) {
	reg := notify.NewSinkRegistry()
	reg.Register("custom", func(_ config.NotificationsConfig, _ notify.SinkBuildDeps) ([]notify.Sink, error) {
		return []notify.Sink{stubNamedSink{name: "custom-1"}}, nil
	})
	sinks, err := reg.Build(config.NotificationsConfig{}, notify.SinkBuildDeps{})
	if err != nil {
		t.Fatalf("Build valid: %v", err)
	}
	if len(sinks) != 1 || sinks[0].Name() != "custom-1" {
		t.Fatalf("sinks = %v, want [custom-1]", sinks)
	}

	// Duplicate sink name rejected.
	regDup := notify.NewSinkRegistry()
	regDup.Register("dup", func(_ config.NotificationsConfig, _ notify.SinkBuildDeps) ([]notify.Sink, error) {
		return []notify.Sink{stubNamedSink{name: "same"}, stubNamedSink{name: "same"}}, nil
	})
	if _, err := regDup.Build(config.NotificationsConfig{}, notify.SinkBuildDeps{}); err == nil || !strings.Contains(err.Error(), "duplicate sink name") {
		t.Fatalf("expected duplicate sink name error, got %v", err)
	}

	// Nil sink rejected.
	regNil := notify.NewSinkRegistry()
	regNil.Register("nil-sink", func(_ config.NotificationsConfig, _ notify.SinkBuildDeps) ([]notify.Sink, error) {
		return []notify.Sink{nil}, nil
	})
	if _, err := regNil.Build(config.NotificationsConfig{}, notify.SinkBuildDeps{}); err == nil || !strings.Contains(err.Error(), "nil sink") {
		t.Fatalf("expected nil sink error, got %v", err)
	}

	// Exceeding MaxOutboxSinks rejected.
	regMany := notify.NewSinkRegistry()
	regMany.Register("many", func(_ config.NotificationsConfig, _ notify.SinkBuildDeps) ([]notify.Sink, error) {
		out := make([]notify.Sink, 0, notify.MaxOutboxSinks+1)
		for i := 0; i <= notify.MaxOutboxSinks; i++ {
			out = append(out, stubNamedSink{name: fmt.Sprintf("s-%d", i)})
		}
		return out, nil
	})
	if _, err := regMany.Build(config.NotificationsConfig{}, notify.SinkBuildDeps{}); err == nil || !strings.Contains(err.Error(), "too many sinks") {
		t.Fatalf("expected too many sinks error, got %v", err)
	}
}
