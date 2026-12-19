// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package juju

import (
	"context"
	"testing"
	"time"

	"github.com/juju/clock/testclock"
	"github.com/juju/errors"
	"github.com/juju/juju/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
)

func newAutoAdvancingClock() *testclock.AutoAdvancingClock {
	clk := testclock.NewClock(time.Now())
	return &testclock.AutoAdvancingClock{Clock: clk, Advance: clk.Advance}
}

func noopWarnf(string, ...map[string]interface{}) {}

// openTimedOut mirrors how juju's api.Open reports a stalled login.
func openTimedOut() error {
	return errors.Annotatef(api.ConnectionOpenTimedOut, "cannot log in")
}

func TestConnectWithRetryRetriesOpenTimeout(t *testing.T) {
	conn := NewMockConnection(gomock.NewController(t))
	calls := 0
	connect := func(context.Context) (api.Connection, error) {
		calls++
		if calls < connectRetryAttempts {
			return nil, openTimedOut()
		}
		return conn, nil
	}

	got, err := connectWithRetry(context.Background(), connect, newAutoAdvancingClock(), time.Second, noopWarnf)

	require.NoError(t, err)
	assert.Equal(t, conn, got)
	assert.Equal(t, connectRetryAttempts, calls)
}

func TestConnectWithRetryDoesNotRetryOtherErrors(t *testing.T) {
	loginRefused := errors.ConstError("invalid entity name or password")
	calls := 0
	connect := func(context.Context) (api.Connection, error) {
		calls++
		return nil, loginRefused
	}

	_, err := connectWithRetry(context.Background(), connect, newAutoAdvancingClock(), time.Second, noopWarnf)

	require.Error(t, err)
	assert.True(t, errors.Is(err, loginRefused))
	assert.Equal(t, 1, calls)
}

func TestConnectWithRetryGivesUpAfterMaxAttempts(t *testing.T) {
	calls := 0
	connect := func(context.Context) (api.Connection, error) {
		calls++
		return nil, openTimedOut()
	}

	_, err := connectWithRetry(context.Background(), connect, newAutoAdvancingClock(), time.Second, noopWarnf)

	require.Error(t, err)
	// The original error is returned, not the retry library's wrapper.
	assert.True(t, errors.Is(err, api.ConnectionOpenTimedOut))
	assert.Contains(t, err.Error(), "cannot log in")
	assert.Equal(t, connectRetryAttempts, calls)
}

func TestConnectWithRetryStopsWhenContextCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	connect := func(context.Context) (api.Connection, error) {
		calls++
		cancel()
		return nil, openTimedOut()
	}

	// A clock that never advances on its own: only the cancelled context can end the wait.
	_, err := connectWithRetry(ctx, connect, testclock.NewClock(time.Now()), time.Hour, noopWarnf)

	require.Error(t, err)
	assert.Equal(t, 1, calls)
}
