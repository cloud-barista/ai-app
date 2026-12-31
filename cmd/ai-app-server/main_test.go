package main

import (
	"context"
	"testing"
	"time"
)

func TestShutdownStopsDeploymentsBesideTheServer(t *testing.T) {
	stopping := make(chan struct{})
	calls := 0
	serverErr, deployErr := shutdown(
		func(ctx context.Context) error {
			select {
			case <-stopping:
				<-ctx.Done()
				return ctx.Err()
			case <-time.After(5 * time.Second):
				t.Error("the deployments were not told to stop while the server still served")
				return nil
			}
		},
		func(ctx context.Context) error {
			if calls++; calls == 1 {
				close(stopping)
			}
			return ctx.Err()
		}, 20*time.Millisecond, 10*time.Second)
	if serverErr == nil || deployErr != nil || calls != 2 {
		t.Errorf("shutdown = %v, %v after %d waits; want the server timeout and two waits for the deployments", serverErr, deployErr, calls)
	}
}
