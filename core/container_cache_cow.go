package core

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/containerd/containerd/v2/core/mount"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	bkcache "github.com/dagger/dagger/engine/snapshots"
	"github.com/dagger/dagger/engine/telemetryattrs"
)

func cowVolumeRoot(volume dagql.ObjectResult[*CacheVolume]) *CacheVolume {
	if root := volume.Self().GenerationRoot.Self(); root != nil {
		return root
	}
	return volume.Self()
}

func (state *ContainerExecState) createCacheGenerations(ctx context.Context, container *Container) error {
	previousByRoot := map[*CacheVolume]dagql.ObjectResult[*CacheVolume]{}
	for _, mnt := range container.Mounts {
		if mnt.CacheSource == nil {
			continue
		}
		volume := mnt.CacheSource.Volume
		if volume.Self() == nil {
			return fmt.Errorf("cache mount %s has no volume", mnt.Target)
		}
		if volume.Self().Sharing != CacheSharingModeCopyOnWrite {
			continue
		}
		root := cowVolumeRoot(volume)
		// An alias added after an execution still shares that execution's
		// generation with the existing mount, rather than sampling latest.
		if previousByRoot[root].Self() == nil || volume.Self().GenerationRoot.Self() != nil {
			previousByRoot[root] = volume
		}
	}
	if len(previousByRoot) == 0 {
		return nil
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return err
	}
	frame := dagql.CurrentCall(ctx)
	if frame == nil {
		return fmt.Errorf("COPY_ON_WRITE requires an execution call")
	}
	execution, err := cache.RecipeDigestForCall(frame)
	if err != nil {
		return err
	}
	generations := map[*CacheVolume]dagql.ObjectResult[*CacheVolume]{}
	for _, mnt := range container.Mounts {
		if mnt.CacheSource == nil || mnt.CacheSource.Volume.Self().Sharing != CacheSharingModeCopyOnWrite {
			continue
		}
		root := cowVolumeRoot(mnt.CacheSource.Volume)
		generation := generations[root]
		if generation.Self() == nil {
			previousID, err := previousByRoot[root].ID()
			if err != nil {
				return err
			}
			if err := srv.Select(ctx, srv.Root(), &generation, dagql.Selector{
				Field: "__cacheVolumeGeneration", View: "v1.0.0-beta.33",
				Args: []dagql.NamedInput{
					{Name: "previous", Value: dagql.NewID[*CacheVolume](previousID)},
					{Name: "execution", Value: dagql.String(execution.String())},
				},
			}); err != nil {
				return err
			}
			generations[root] = generation
		}
		state.CacheGenerations = append(state.CacheGenerations, cacheMountGeneration{Target: mnt.Target, Volume: generation})
	}
	return nil
}

func (state *ContainerExecState) applyCacheGenerations(container *Container) {
	for _, g := range state.CacheGenerations {
		for i := range container.Mounts {
			if container.Mounts[i].Target == g.Target {
				container.Mounts[i].CacheSource = &CacheMountSource{Volume: g.Volume}
			}
		}
	}
}

// setupCOWMount keeps aliases of the same cache volume on the same private
// fork. Services also get isolated writes, but have no successful finite exec
// boundary at which to publish their cache state.
func setupCOWMount(ctx context.Context, state *execMountState, volume dagql.ObjectResult[*CacheVolume], mounted map[*CacheVolume]*execMountState, output bool) error {
	if err := checkCOWBackend(); err != nil {
		return err
	}
	if first := mounted[cowVolumeRoot(volume)]; first != nil {
		state.Selector = first.Selector
		switch {
		case first.OutputMutable != nil:
			state.SourceRef = first.OutputMutable
		case first.ActiveRef != nil:
			state.SourceRef = first.ActiveRef
		default:
			return fmt.Errorf("cache aliases require a writable copy-on-write mount")
		}
		return nil
	}
	var input bkcache.ImmutableRef
	var selector string
	var err error
	if output {
		input, selector, err = prepareCOWInput(ctx, volume)
	} else {
		query, queryErr := CurrentQuery(ctx)
		if queryErr != nil {
			return queryErr
		}
		var known bool
		input, selector, known, err = volume.Self().pinCOWState(ctx, query.SnapshotManager())
		if err == nil && !known {
			root := volume.Self()
			if root.GenerationRoot.Self() != nil {
				root = root.GenerationRoot.Self()
			}
			input, selector, known, err = root.pinCOWState(ctx, query.SnapshotManager())
			if err == nil && !known {
				var source bkcache.ImmutableRef
				source, selector, err = root.sourceSnapshot(ctx)
				if err == nil && source != nil {
					input, err = query.SnapshotManager().PinSnapshot(ctx, source.SnapshotID())
				}
			}
		}
	}
	if err != nil {
		return err
	}
	state.SourceRef, state.COWInput, state.Selector, state.COWVolume = input, input, selector, volume
	if output && !state.Readonly {
		state.ApplyOutput = func(ref bkcache.ImmutableRef) error { return installCOWOutput(ctx, volume, ref) }
	}
	mounted[cowVolumeRoot(volume)] = state
	status, snapshotID := telemetryattrs.CacheVolumeStateNew, ""
	if input != nil {
		status, snapshotID = telemetryattrs.CacheVolumeStateReused, input.SnapshotID()
	}
	reportCacheVolumeMount(ctx, volume.Self(), state.Dest, status, telemetryattrs.CacheVolumeSnapshotAttr, snapshotID)
	return nil
}

// Read the process's actual exit code. Expect=ANY can accept a nonzero result,
// but that must not commit writes to a copy-on-write cache volume.
func cowExecExitCode(ctx context.Context, mounts []*execMountState) (int, error) {
	for _, state := range mounts {
		if state.Dest != engineutil.MetaMountDestPath {
			continue
		}
		var ref bkcache.Ref
		if state.OutputMutable != nil {
			ref = state.OutputMutable
		} else {
			ref = state.OutputImmutable
		}
		if ref == nil {
			return 0, fmt.Errorf("missing exec metadata for copy-on-write cache")
		}
		var code int
		err := MountRef(ctx, ref, func(root string, _ *mount.Mount) error {
			content, err := os.ReadFile(filepath.Join(root, engineutil.MetaMountExitCodePath))
			if err != nil {
				return err
			}
			code, err = strconv.Atoi(strings.TrimSpace(string(content)))
			return err
		}, mountRefAsReadOnly)
		return code, err
	}
	return 0, fmt.Errorf("missing exec metadata mount for copy-on-write cache")
}
