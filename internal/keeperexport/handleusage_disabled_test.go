package keeperexport

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// A disabled exporter has nothing to deliver, so traffic must not turn its
// status into a blocked state.
func TestHandleUsageWhileDisabledKeepsDisabledStatus(t *testing.T) {
	var runtime Runtime
	if err := runtime.Apply(context.Background(), config.UsageExportConfig{}); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	runtime.HandleUsage(context.Background(), probeRecord())

	assertDisabledWithoutError(t, &runtime)
}

// An event already in flight while the exporter is switched off fails against
// the closed outbox after the fact; that late failure must not be recorded.
func TestLateUsageErrorAfterDisableIsIgnored(t *testing.T) {
	runtime, _ := newBoundProbeRuntime(t)
	if err := runtime.Apply(context.Background(), config.UsageExportConfig{}); err != nil {
		t.Fatalf("Apply() error = %v", err)
	}

	runtime.recordUsageError(classifyAppendError(ErrOutboxClosed))

	assertDisabledWithoutError(t, runtime)
}

func assertDisabledWithoutError(t *testing.T, runtime *Runtime) {
	t.Helper()
	status, err := runtime.ManagementStatus(context.Background())
	if err != nil {
		t.Fatalf("ManagementStatus() error = %v", err)
	}
	if status.State != StateDisabled || status.Enabled || status.LastError != nil {
		t.Fatalf("state = %q enabled = %v lastError = %+v, want disabled without error", status.State, status.Enabled, status.LastError)
	}
}
