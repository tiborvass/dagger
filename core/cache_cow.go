package core

import (
	"context"
	"errors"
	"fmt"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/util/layercopy"
)

// The mode is version-gated independently of the existing sharing policies.
// Directory generations and remote seed discovery will use this lifecycle too;
// until then, reject the unsupported backend instead of silently losing CoW.
func checkCOWBackend() error {
	if currentCacheVolumeDir() != nil {
		return fmt.Errorf("COPY_ON_WRITE requires snapshot-backed cache volumes; cache-volumes-dir is not supported")
	}
	return nil
}

// NewCacheGeneration creates a persistable record belonging to an execution.
// The public volume remains the stable lookup handle. Chained executions keep
// their predecessor as a dependency rather than rereading the moving handle.
func NewCacheGeneration(previous dagql.ObjectResult[*CacheVolume]) (*CacheVolume, error) {
	if previous.Self() == nil || previous.Self().Sharing != CacheSharingModeCopyOnWrite {
		return nil, fmt.Errorf("cache generation requires a COPY_ON_WRITE volume")
	}
	root := previous
	var parent dagql.ObjectResult[*CacheVolume]
	if previous.Self().GenerationRoot.Self() != nil {
		root, parent = previous.Self().GenerationRoot, previous
	}
	v := root.Self()
	generation := NewCache(v.Key, v.Namespace, dagql.Null[dagql.ObjectResult[*Directory]](), v.Sharing, v.Owner)
	generation.GenerationRoot, generation.GenerationParent = root, parent
	return generation, nil
}

func (cache *CacheVolume) cowLinksLocked() []dagql.PersistedSnapshotRefLink {
	var links []dagql.PersistedSnapshotRefLink
	if cache.snapshotID != "" {
		links = append(links, dagql.PersistedSnapshotRefLink{RefKey: cache.snapshotID, Role: "snapshot", Independent: true})
	}
	if cache.cowInputID != "" {
		links = append(links, dagql.PersistedSnapshotRefLink{RefKey: cache.cowInputID, Role: "input", Independent: true})
	}
	return links
}

func (cache *CacheVolume) releaseCOW(ctx context.Context) error {
	cache.mu.Lock()
	output, input := cache.cowSnapshot, cache.cowInput
	cache.cowSnapshot, cache.cowInput = nil, nil
	cache.mu.Unlock()
	var err error
	if output != nil {
		err = errors.Join(err, output.Release(ctx))
	}
	if input != nil {
		err = errors.Join(err, input.Release(ctx))
	}
	return err
}

// pinCOWState pins a completed generation (or the input of an accepted nonzero
// execution). The short lock prevents publication/GC from retiring the chosen
// snapshot before the independent pin has been acquired. Missing remote-local
// backing is a cache miss, never a reason to replay an already cached artifact.
func (cache *CacheVolume) pinCOWState(ctx context.Context, manager bkcache.SnapshotManager) (bkcache.ImmutableRef, string, bool, error) {
	cache.backingMu.Lock()
	defer cache.backingMu.Unlock()
	cache.mu.Lock()
	defer cache.mu.Unlock()
	id, known := cache.snapshotID, cache.snapshotID != ""
	if id == "" && cache.cowInputSelected {
		id, known = cache.cowInputID, true
	}
	selector := cache.selector
	if selector == "" {
		selector = "/"
	}
	if id == "" {
		return nil, selector, known, nil
	}
	ref, err := manager.PinSnapshot(ctx, id)
	if httpSnapshotUnavailable(err) {
		return nil, selector, false, nil
	}
	return ref, selector, true, err
}

// prepareCOWInput runs only after an execution cache miss. It makes the exact
// input generation an owned, persisted snapshot link before the process runs.
func prepareCOWInput(ctx context.Context, self dagql.ObjectResult[*CacheVolume]) (bkcache.ImmutableRef, string, error) {
	if err := checkCOWBackend(); err != nil {
		return nil, "", err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, "", err
	}
	manager := query.SnapshotManager()
	cache := self.Self()
	cache.backingMu.Lock()
	defer cache.backingMu.Unlock()
	if cache.GenerationRoot.Self() == nil {
		return nil, "", fmt.Errorf("COPY_ON_WRITE mount has no execution generation")
	}
	cache.mu.Lock()
	selected := cache.cowInputSelected
	inputID, selector := cache.cowInputID, cache.selector
	cache.mu.Unlock()
	if selected {
		if inputID == "" {
			return nil, selector, nil
		}
		ref, err := manager.PinSnapshot(ctx, inputID)
		return ref, selector, err
	}

	root := cache.GenerationRoot.Self()
	var input bkcache.ImmutableRef
	var known bool
	if parent := cache.GenerationParent.Self(); parent != nil {
		input, selector, known, err = parent.pinCOWState(ctx, manager)
		if err != nil {
			return nil, "", err
		}
	}
	if !known {
		input, selector, known, err = root.pinCOWState(ctx, manager)
		if err != nil {
			return nil, "", err
		}
	}
	if !known {
		source, sourceSelector, err := root.sourceSnapshot(ctx)
		if err != nil {
			return nil, "", err
		}
		selector = sourceSelector
		if source != nil {
			input, err = manager.PinSnapshot(ctx, source.SnapshotID())
			if err != nil {
				return nil, "", err
			}
		}
	}
	if selector == "" {
		selector = "/"
	}
	cache.mu.Lock()
	cache.cowInput, cache.cowInputSelected, cache.selector = input, true, selector
	if input != nil {
		cache.cowInputID = input.SnapshotID()
	}
	cache.mu.Unlock()
	dagCache, err := dagql.EngineCache(ctx)
	if err == nil {
		err = dagCache.SyncResultSnapshotOwnerLeases(ctx, self)
	}
	if err != nil {
		cache.mu.Lock()
		cache.cowInput, cache.cowInputID, cache.cowInputSelected = nil, "", false
		cache.mu.Unlock()
		if input != nil {
			_ = input.Release(context.WithoutCancel(ctx))
		}
		return nil, "", fmt.Errorf("own cache input generation: %w", err)
	}
	if input == nil {
		return nil, selector, nil
	}
	pin, err := manager.PinSnapshot(ctx, input.SnapshotID())
	return pin, selector, err
}

// installCOWOutput takes ownership only on success. Generation outputs are
// immutable: a replay of the artifact may keep the first successful state.
func installCOWOutput(ctx context.Context, self dagql.ObjectResult[*CacheVolume], output bkcache.ImmutableRef) error {
	cache := self.Self()
	cache.backingMu.Lock()
	defer cache.backingMu.Unlock()
	cache.mu.Lock()
	if cache.snapshotID != "" {
		cache.mu.Unlock()
		_ = output.Release(context.WithoutCancel(ctx))
		return nil
	}
	cache.cowSnapshot, cache.snapshotID = output, output.SnapshotID()
	cache.mu.Unlock()
	dagCache, err := dagql.EngineCache(ctx)
	if err == nil {
		err = dagCache.SyncResultSnapshotOwnerLeases(ctx, self)
	}
	if err != nil {
		cache.mu.Lock()
		cache.cowSnapshot, cache.snapshotID = nil, ""
		cache.mu.Unlock()
		return fmt.Errorf("own cache output generation: %w", err)
	}
	return nil
}

// publishCOWGeneration advances only the stable handle, after all execution
// outputs have committed. Old generations remain owned by their DAG results.
// A lease failure restores the old handle; publication never exposes an
// unowned snapshot. No lock is held while running a process.
func publishCOWGeneration(ctx context.Context, generation dagql.ObjectResult[*CacheVolume]) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	ref, selector, known, err := generation.Self().pinCOWState(ctx, query.SnapshotManager())
	if err != nil || !known || ref == nil {
		return err
	}
	rootResult := generation.Self().GenerationRoot
	root := rootResult.Self()
	root.backingMu.Lock()
	defer root.backingMu.Unlock()
	root.mu.Lock()
	old, oldID, oldSelector := root.cowSnapshot, root.snapshotID, root.selector
	// A decoded root has no open ref yet. Keep an independent pin on its old
	// state across lease replacement, including a failed replacement/rollback.
	if old == nil && oldID != "" {
		old, err = query.SnapshotManager().PinSnapshot(ctx, oldID)
		if err != nil && !httpSnapshotUnavailable(err) {
			root.mu.Unlock()
			_ = ref.Release(context.WithoutCancel(ctx))
			return err
		}
	}
	root.cowSnapshot, root.snapshotID, root.selector = ref, ref.SnapshotID(), selector
	root.mu.Unlock()
	dagCache, err := dagql.EngineCache(ctx)
	if err == nil {
		err = dagCache.SyncResultSnapshotOwnerLeases(ctx, rootResult)
	}
	if err != nil {
		root.mu.Lock()
		root.cowSnapshot, root.snapshotID, root.selector = old, oldID, oldSelector
		root.mu.Unlock()
		_ = ref.Release(context.WithoutCancel(ctx))
		return fmt.Errorf("publish cache generation: %w", err)
	}
	if old != nil {
		_ = old.Release(context.WithoutCancel(ctx))
	}
	return nil
}

// Adapted from Guillaume de Rouville's prepareExecSeedMount in #15421.
// Flattening bounds snapshot ancestry. It may copy data and is not O(1).
func forkCOWSnapshot(ctx context.Context, manager bkcache.SnapshotManager, prior bkcache.ImmutableRef, desc string) (bkcache.MutableRef, error) {
	const maxDepth = 16
	id := ""
	if prior != nil {
		id = prior.SnapshotID()
	}
	depth := 0
	for id != "" && depth < maxDepth {
		var err error
		id, err = manager.SnapshotParent(ctx, id)
		if err != nil {
			return nil, err
		}
		depth++
	}
	if depth < maxDepth {
		return manager.New(ctx, prior, bkcache.WithDescription(desc))
	}
	flat, err := manager.New(ctx, nil, bkcache.WithDescription(desc))
	if err != nil {
		return nil, err
	}
	err = MountRef(ctx, flat, func(dst string, dstMount *mount.Mount) error {
		copier, err := layercopy.NewCopier(layercopy.Mount{Root: dst, Mount: dstMount})
		if err != nil {
			return err
		}
		defer copier.Close()
		return MountRef(ctx, prior, func(src string, srcMount *mount.Mount) error {
			return copier.Copy(ctx, layercopy.Mount{Root: src, Mount: srcMount}, "/", "/", layercopy.CopyOptions{CopyDirContents: true, ReplaceExisting: true, DisableSourceHardlinks: true})
		}, mountRefAsReadOnly)
	})
	if err != nil {
		_ = flat.Release(context.WithoutCancel(ctx))
		return nil, err
	}
	return flat, nil
}
