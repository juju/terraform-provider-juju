// Copyright 2026 Canonical Ltd.
// Licensed under the Apache License, Version 2.0, see LICENCE file for details.

package juju

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/juju/errors"
	"github.com/juju/juju/environs/manual"
	"github.com/juju/juju/rpc/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProvisioningClient records how many AddMachines calls run at once.
type fakeProvisioningClient struct {
	manual.ProvisioningClientAPI

	inFlight    atomic.Int32
	maxInFlight atomic.Int32
	err         error
}

func (f *fakeProvisioningClient) AddMachines(_ context.Context, args []params.AddMachineParams) ([]params.AddMachinesResult, error) {
	n := f.inFlight.Add(1)
	defer f.inFlight.Add(-1)
	for {
		current := f.maxInFlight.Load()
		if n <= current || f.maxInFlight.CompareAndSwap(current, n) {
			break
		}
	}
	// Hold the call open long enough for unserialised calls to overlap.
	time.Sleep(10 * time.Millisecond)
	if f.err != nil {
		return nil, f.err
	}
	return []params.AddMachinesResult{{Machine: "0"}}, nil
}

func TestLockedProvisioningClientSerialisesAddMachines(t *testing.T) {
	fake := &fakeProvisioningClient{}
	client := lockedProvisioningClient{ProvisioningClientAPI: fake, mu: &sync.Mutex{}}

	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := client.AddMachines(context.Background(), []params.AddMachineParams{{}})
			assert.NoError(t, err)
		}()
	}
	wg.Wait()

	assert.Equal(t, int32(1), fake.maxInFlight.Load())
}

func TestLockedProvisioningClientWaitsForProvidedLock(t *testing.T) {
	// While someone else holds the lock (createMachine holds createMu around
	// AddMachines), the wrapped AddMachines must not run.
	mu := &sync.Mutex{}
	client := lockedProvisioningClient{ProvisioningClientAPI: &fakeProvisioningClient{}, mu: mu}

	mu.Lock()
	done := make(chan struct{})
	go func() {
		_, _ = client.AddMachines(context.Background(), []params.AddMachineParams{{}})
		close(done)
	}()

	select {
	case <-done:
		t.Fatal("AddMachines ran while the lock was held")
	case <-time.After(50 * time.Millisecond):
	}
	mu.Unlock()
	<-done
}

func TestLockedProvisioningClientPassesThroughResults(t *testing.T) {
	client := lockedProvisioningClient{ProvisioningClientAPI: &fakeProvisioningClient{}, mu: &sync.Mutex{}}
	results, err := client.AddMachines(context.Background(), []params.AddMachineParams{{}})
	require.NoError(t, err)
	assert.Equal(t, []params.AddMachinesResult{{Machine: "0"}}, results)

	wantErr := errors.New("cannot add a new machine: transaction aborted")
	client = lockedProvisioningClient{ProvisioningClientAPI: &fakeProvisioningClient{err: wantErr}, mu: &sync.Mutex{}}
	_, err = client.AddMachines(context.Background(), []params.AddMachineParams{{}})
	assert.Equal(t, wantErr, err)
}
