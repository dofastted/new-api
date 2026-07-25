package pricingruntime

import (
	"errors"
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

func TestStore_PublishRejectsRevisionDowngrade(t *testing.T) {
	store := NewStore()
	newer := &PricingGeneration{
		Revision:             10,
		OfficialSnapshotID:   "op_new",
		BuiltFromInputsHash:  "hash-new",
		ExactAliases:         map[string]string{"n": "N"},
		Prices:               map[string]ResolvedPrice{"N": {CanonicalModelID: "N", Authority: AuthorityOfficial}},
		ModifierPolicies:     map[string]ModifierPolicy{},
		Shadow:               true,
	}
	require.NoError(t, store.Publish(newer))
	assert.Equal(t, int64(10), store.LoadedRevision())

	older := &PricingGeneration{
		Revision:             9,
		OfficialSnapshotID:   "op_old",
		BuiltFromInputsHash:  "hash-old",
		ExactAliases:         map[string]string{"o": "O"},
		Prices:               map[string]ResolvedPrice{"O": {CanonicalModelID: "O", Authority: AuthorityOfficial}},
		ModifierPolicies:     map[string]ModifierPolicy{},
		Shadow:               true,
	}
	err := store.Publish(older)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrGenerationRevisionDowngrade)
	assert.Equal(t, int64(10), store.LoadedRevision())
	loaded := store.Load()
	require.NotNil(t, loaded)
	assert.Equal(t, "op_new", loaded.OfficialSnapshotID)
}

func TestStore_PublishSameRevisionRequiresSameIdentity(t *testing.T) {
	store := NewStore()
	first := &PricingGeneration{
		Revision:             5,
		OfficialSnapshotID:   "op_a",
		BuiltFromInputsHash:  "hash-a",
		ExactAliases:         map[string]string{"a": "A"},
		Prices:               map[string]ResolvedPrice{"A": {CanonicalModelID: "A", Authority: AuthorityOfficial}},
		ModifierPolicies:     map[string]ModifierPolicy{},
		Shadow:               true,
	}
	require.NoError(t, store.Publish(first))

	// Idempotent same identity.
	require.NoError(t, store.Publish(first.Clone()))
	assert.Equal(t, int64(5), store.LoadedRevision())

	// Same revision, different snapshot/hash → fail closed.
	mismatch := first.Clone()
	mismatch.OfficialSnapshotID = "op_b"
	mismatch.BuiltFromInputsHash = "hash-b"
	err := store.Publish(mismatch)
	require.Error(t, err)
	assert.ErrorIs(t, err, ErrGenerationSameRevisionMismatch)
	assert.Equal(t, "op_a", store.Load().OfficialSnapshotID)
}

func TestStore_ConcurrentPublishMonotonicNoDowngrade(t *testing.T) {
	store := NewStore()
	base := &PricingGeneration{
		Revision:            1,
		OfficialSnapshotID:  "op_1",
		BuiltFromInputsHash: "h1",
		ExactAliases:        map[string]string{"a": "A"},
		Prices:              map[string]ResolvedPrice{"A": {CanonicalModelID: "A", Authority: AuthorityOfficial}},
		ModifierPolicies:    map[string]ModifierPolicy{},
		Shadow:              true,
	}
	require.NoError(t, store.Publish(base))

	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	// Race higher and lower revisions concurrently.
	for range 32 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			gen := &PricingGeneration{
				Revision:            3,
				OfficialSnapshotID:  "op_3",
				BuiltFromInputsHash: "h3",
				ExactAliases:        map[string]string{"c": "C"},
				Prices:              map[string]ResolvedPrice{"C": {CanonicalModelID: "C", Authority: AuthorityOfficial}},
				ModifierPolicies:    map[string]ModifierPolicy{},
				Shadow:              true,
			}
			if err := store.Publish(gen); err != nil &&
				!errors.Is(err, ErrGenerationRevisionDowngrade) &&
				!errors.Is(err, ErrGenerationSameRevisionMismatch) {
				errCh <- err
			}
		}()
		go func() {
			defer wg.Done()
			gen := &PricingGeneration{
				Revision:            2,
				OfficialSnapshotID:  "op_2",
				BuiltFromInputsHash: "h2",
				ExactAliases:        map[string]string{"b": "B"},
				Prices:              map[string]ResolvedPrice{"B": {CanonicalModelID: "B", Authority: AuthorityOfficial}},
				ModifierPolicies:    map[string]ModifierPolicy{},
				Shadow:              true,
			}
			// May succeed if it wins before rev 3, or fail as downgrade after.
			_ = store.Publish(gen)
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		require.NoError(t, err)
	}
	// Final loaded revision must be the max successfully published (2 or 3), never < 1.
	loaded := store.LoadedRevision()
	assert.GreaterOrEqual(t, loaded, int64(1))
	assert.LessOrEqual(t, loaded, int64(3))
	// Once 3 is observed, it must stick (no downgrade to 2 after).
	if loaded == 3 {
		assert.Equal(t, "op_3", store.Load().OfficialSnapshotID)
		err := store.Publish(&PricingGeneration{
			Revision:            2,
			OfficialSnapshotID:  "op_2",
			BuiltFromInputsHash: "h2",
			ExactAliases:        map[string]string{"b": "B"},
			Prices:              map[string]ResolvedPrice{"B": {CanonicalModelID: "B", Authority: AuthorityOfficial}},
			ModifierPolicies:    map[string]ModifierPolicy{},
			Shadow:              true,
		})
		require.ErrorIs(t, err, ErrGenerationRevisionDowngrade)
		assert.Equal(t, int64(3), store.LoadedRevision())
	}
}

func TestStore_SnapshotRestoreSwapForTestIsolation(t *testing.T) {
	store := NewStore()
	first := &PricingGeneration{
		Revision:            4,
		OfficialSnapshotID:  "op_iso_4",
		BuiltFromInputsHash: "h4",
		ExactAliases:        map[string]string{"a": "A"},
		Prices:              map[string]ResolvedPrice{"A": {CanonicalModelID: "A", Authority: AuthorityOfficial}},
		ModifierPolicies:    map[string]ModifierPolicy{},
		Shadow:              true,
	}
	require.NoError(t, store.Publish(first))
	snap := store.SnapshotForTest()
	assert.Equal(t, int64(4), snap.revision)

	// Isolation: clear then publish a lower revision that production Publish would reject against the prior state.
	store.ClearForTest()
	assert.Equal(t, int64(0), store.LoadedRevision())
	low := &PricingGeneration{
		Revision:            1,
		OfficialSnapshotID:  "op_iso_1",
		BuiltFromInputsHash: "h1",
		ExactAliases:        map[string]string{"b": "B"},
		Prices:              map[string]ResolvedPrice{"B": {CanonicalModelID: "B", Authority: AuthorityOfficial}},
		ModifierPolicies:    map[string]ModifierPolicy{},
		Shadow:              true,
	}
	require.NoError(t, store.Publish(low))
	assert.Equal(t, int64(1), store.LoadedRevision())

	// Restore prior complete generation without going through Publish monotonic path.
	store.RestoreForTest(snap)
	assert.Equal(t, int64(4), store.LoadedRevision())
	require.NotNil(t, store.Load())
	assert.Equal(t, "op_iso_4", store.Load().OfficialSnapshotID)

	// Production Publish still refuses downgrade after restore.
	err := store.Publish(low)
	require.ErrorIs(t, err, ErrGenerationRevisionDowngrade)
	assert.Equal(t, int64(4), store.LoadedRevision())

	// SwapForTest installs temporary state and returns previous for restore.
	prev := store.SwapForTest(low)
	assert.Equal(t, int64(1), store.LoadedRevision())
	assert.Equal(t, "op_iso_1", store.Load().OfficialSnapshotID)
	store.RestoreForTest(prev)
	assert.Equal(t, int64(4), store.LoadedRevision())
	assert.Equal(t, "op_iso_4", store.Load().OfficialSnapshotID)

	// Empty swap clears without touching Publish rules.
	prev = store.SwapForTest(nil)
	assert.Equal(t, int64(0), store.LoadedRevision())
	assert.Nil(t, store.Load())
	store.RestoreForTest(prev)
	assert.Equal(t, int64(4), store.LoadedRevision())
}
