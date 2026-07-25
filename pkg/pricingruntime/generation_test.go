package pricingruntime

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStore_PublishCompleteOldOrNewOnly(t *testing.T) {
	store := NewStore()
	oldGen := &PricingGeneration{
		Revision:         1,
		ExactAliases:     map[string]string{"a": "A"},
		Prices:           map[string]ResolvedPrice{"A": {CanonicalModelID: "A", Authority: AuthorityOfficial}},
		ModifierPolicies: map[string]ModifierPolicy{},
		Shadow:           true,
	}
	require.NoError(t, store.Publish(oldGen))
	assert.Equal(t, int64(1), store.LoadedRevision())

	// Concurrent readers always see complete objects.
	var wg sync.WaitGroup
	errCh := make(chan error, 32)
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				gen := store.Load()
				if gen == nil {
					errCh <- assert.AnError
					return
				}
				if err := gen.Validate(); err != nil {
					errCh <- err
					return
				}
			}
		}()
	}

	newGen := &PricingGeneration{
		Revision:         2,
		ExactAliases:     map[string]string{"b": "B"},
		Prices:           map[string]ResolvedPrice{"B": {CanonicalModelID: "B", Authority: AuthorityLocal}},
		ModifierPolicies: map[string]ModifierPolicy{},
		Shadow:           true,
	}
	require.NoError(t, store.Publish(newGen))
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	assert.Equal(t, int64(2), store.LoadedRevision())
	loaded := store.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, "B", loaded.ExactAliases["b"])
}

func TestStore_BuildFailureDoesNotAdvanceLoadedRevision(t *testing.T) {
	store := NewStore()
	good := &PricingGeneration{
		Revision:         5,
		ExactAliases:     map[string]string{},
		Prices:           map[string]ResolvedPrice{},
		ModifierPolicies: map[string]ModifierPolicy{},
	}
	require.NoError(t, store.Publish(good))
	assert.Equal(t, int64(5), store.LoadedRevision())

	// Incomplete generation must not publish.
	bad := &PricingGeneration{Revision: 6}
	err := store.Publish(bad)
	require.Error(t, err)
	assert.Equal(t, int64(5), store.LoadedRevision())
	loaded := store.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, int64(5), loaded.Revision)
}

func TestStore_PublishOnlyRecovery(t *testing.T) {
	store := NewStore()
	prepared := &PricingGeneration{
		Revision:           9,
		OfficialSnapshotID: "op_committed",
		ExactAliases:       map[string]string{"x": "X"},
		Prices: map[string]ResolvedPrice{
			"X": {CanonicalModelID: "X", Authority: AuthorityOfficial},
		},
		ModifierPolicies: map[string]ModifierPolicy{},
		Shadow:           true,
	}
	// Simulate crash after DB commit: memory still empty, then publish-only recovery.
	require.Nil(t, store.Load())
	require.NoError(t, store.PublishOnly(prepared))
	assert.Equal(t, int64(9), store.LoadedRevision())
	assert.Equal(t, "op_committed", store.Load().OfficialSnapshotID)
}
