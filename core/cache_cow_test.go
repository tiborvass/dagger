package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/snapshots/testutil"
	"github.com/stretchr/testify/require"
)

func TestCOWGenerationsSurviveRestart(t *testing.T) {
	store := testutil.NewStore(t)
	path := filepath.Join(t.TempDir(), "cache.db")
	ctx, cache, srv := transferCache(t, store, path, "before")
	srv.InstallObject(dagql.NewClass[*CacheVolume](srv))
	root := attachTransferObject(t, ctx, cache, srv, "before", "cowRoot", NewCache("inc", "test", dagql.Null[dagql.ObjectResult[*Directory]](), CacheSharingModeCopyOnWrite, ""))
	newGeneration := func(previous dagql.ObjectResult[*CacheVolume], field string) dagql.ObjectResult[*CacheVolume] {
		value, err := NewCacheGeneration(previous)
		require.NoError(t, err)
		return attachTransferObject(t, ctx, cache, srv, "before", field, value)
	}
	first := newGeneration(root, "first")
	input, _, err := prepareCOWInput(ctx, first)
	require.NoError(t, err)
	require.Nil(t, input)
	output, _ := store.Build(t, nil, "query-cache.bin", "first")
	pin, err := store.Manager.PinSnapshot(ctx, output.SnapshotID())
	require.NoError(t, err)
	require.NoError(t, installCOWOutput(ctx, first, pin))
	require.NoError(t, publishCOWGeneration(ctx, first))

	second := newGeneration(root, "second")
	input, _, err = prepareCOWInput(ctx, second)
	require.NoError(t, err)
	require.Equal(t, output.SnapshotID(), input.SnapshotID())
	require.NoError(t, input.Release(ctx))
	next, _ := store.Build(t, output, "query-cache.bin", "second")
	pin, err = store.Manager.PinSnapshot(ctx, next.SnapshotID())
	require.NoError(t, err)
	require.NoError(t, installCOWOutput(ctx, second, pin))
	require.NoError(t, publishCOWGeneration(ctx, second))

	// The chain's exact input stays attached even after the moving root changes.
	chain := newGeneration(first, "chain")
	input, _, err = prepareCOWInput(ctx, chain)
	require.NoError(t, err)
	require.Equal(t, output.SnapshotID(), input.SnapshotID())
	require.NoError(t, input.Release(ctx))
	id, err := cache.PersistedResultID(chain)
	require.NoError(t, err)
	require.NoError(t, cache.ReleaseSession(ctx, "before"))
	require.NoError(t, cache.Close(ctx))
	store.Reload(t)
	ctx, cache, srv = transferCache(t, store, path, "after")
	srv.InstallObject(dagql.NewClass[*CacheVolume](srv))
	require.Equal(t, dagql.CachePersistenceResetNone, cache.PersistenceResetReason())
	require.NoError(t, bkcache.ReleaseTransferLeasesAfterRestart(ctx, store.Leases))
	store.GC(t)
	loaded, err := cache.LoadResultByResultID(ctx, "after", srv, id)
	require.NoError(t, err)
	restored := loaded.(dagql.ObjectResult[*CacheVolume])
	require.NotNil(t, restored.Self().GenerationParent.Self())
	input, _, err = prepareCOWInput(ctx, restored)
	require.NoError(t, err)
	require.Equal(t, output.SnapshotID(), input.SnapshotID())
	require.NoError(t, input.Release(ctx))
	latest, _, known, err := restored.Self().GenerationRoot.Self().pinCOWState(ctx, store.Manager)
	require.NoError(t, err)
	require.True(t, known)
	require.Equal(t, next.SnapshotID(), latest.SnapshotID())
	require.NoError(t, latest.Release(ctx))
}

func TestCOWTransferKeepsDependenciesWithoutScratchState(t *testing.T) {
	raw := json.RawMessage(`{"form":"native","key":"inc","sharing":"COPY_ON_WRITE","generationRootResultID":11,"generationParentResultID":12,"inputSelected":true,"selector":"/"}`)
	visit := dagql.PersistedPayloadVisit{Payload: raw, SnapshotLinks: []dagql.PersistedSnapshotRefLink{
		{Role: "input", RefKey: "before"}, {Role: "snapshot", RefKey: "after"},
	}}
	foreign, err := foreignFamilyCodec("CacheVolume").NormalizeForeign(visit)
	require.NoError(t, err)
	visit.Payload, visit.SnapshotLinks = foreign.JSON, nil
	require.NoError(t, foreignFamilyCodec("CacheVolume").ValidateForeign(visit))
	var ids []uint64
	moved, err := persistedCacheVolumeVisitor.VisitPersistedReferences(visit, func(ref *dagql.PersistedRef) error {
		ids = append(ids, ref.ResultID)
		ref.ResultID += 100
		return nil
	})
	require.NoError(t, err)
	require.ElementsMatch(t, []uint64{11, 12}, ids)
	var payload persistedCacheVolumePayload
	require.NoError(t, json.Unmarshal(moved, &payload))
	require.False(t, payload.InputSelected)
	require.Equal(t, uint64(111), payload.GenerationRootResultID)
	require.Equal(t, uint64(112), payload.GenerationParentResultID)
	visit.Payload = moved
	require.NoError(t, foreignFamilyCodec("CacheVolume").ValidateForeign(visit))
}

// Adapt the immutable dep-graph/CGU seed fixture from #15422. A flattened
// writable fork must never hardlink back into its immutable input snapshot.
func TestCOWFlattenKeepsSeedImmutable(t *testing.T) {
	store := testutil.NewStore(t)
	ctx := t.Context()
	original := strings.Repeat("original", 1024)
	seed, _ := store.Build(t, nil, "dep-graph.bin", original)
	for range 16 {
		seed, _ = store.Build(t, seed, "", "")
	}
	fork, err := forkCOWSnapshot(ctx, store.Manager, seed, "flatten regression")
	require.NoError(t, err)
	defer fork.Release(ctx)
	require.NoError(t, MountRef(ctx, fork, func(root string, _ *mount.Mount) error {
		return os.WriteFile(filepath.Join(root, "dep-graph.bin"), []byte("changed"), 0640)
	}))
	require.NoError(t, MountRef(ctx, seed, func(root string, _ *mount.Mount) error {
		data, err := os.ReadFile(filepath.Join(root, "dep-graph.bin"))
		require.NoError(t, err)
		require.Equal(t, original, string(data))
		return nil
	}, mountRefAsReadOnly))
}
