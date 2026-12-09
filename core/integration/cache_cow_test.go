package core

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"sync"

	"dagger.io/dagger"
	"dagger.io/dagger/core"
	"github.com/dagger/testctx"
	"github.com/stretchr/testify/require"
)

// Adapted from Guillaume de Rouville's success, failure and concurrent-write
// scenarios in #15421 (00b88769c2b0924b851d75f0de388b03ca24feec).
func (CacheSuite) TestCopyOnWriteLifecycle(ctx context.Context, t *testctx.T) {
	dag := core.NewQuery(connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.33")))
	volume := dag.CacheVolume(rand.Text(), core.CacheVolumeOpts{Sharing: core.CacheSharingModeCopyOnWrite})
	base := dag.Container().From(alpineImage).WithMountedCache("/inc", volume)
	first := base.WithExec([]string{"sh", "-ec", "echo v1 > /inc/state"})
	_, err := first.Sync(ctx)
	require.NoError(t, err)
	_, err = base.WithExec([]string{"sh", "-ec", `test "$(cat /inc/state)" = v1; echo v2 > /inc/state`}).Sync(ctx)
	require.NoError(t, err)

	_, err = base.WithExec([]string{"sh", "-c", "echo corrupt > /inc/state; exit 1"}).Sync(ctx)
	require.Error(t, err)
	accepted := base.WithExec([]string{"sh", "-c", "echo accepted-failure > /inc/state; exit 2"}, core.ContainerWithExecOpts{Expect: core.ReturnTypeAny})
	_, err = accepted.Sync(ctx)
	require.NoError(t, err)
	out, err := accepted.WithExec([]string{"cat", "/inc/state"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "v2\n", out, "an accepted failure inherits its unchanged input")
	out, err = base.WithExec([]string{"cat", "/inc/state"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "v2\n", out, "failed writes must not advance the shared handle")

	// A later build advanced the shared handle, but this chain still owns v1.
	out, err = first.WithExec([]string{"cat", "/inc/state"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "v1\n", out)
	out, err = first.WithMountedCache("/alias", volume).
		WithExec([]string{"sh", "-ec", `echo alias > /alias/state; cat /inc/state`}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "alias\n", out, "an alias added after an exec shares its private fork")
}

func (CacheSuite) TestCopyOnWriteConcurrentForks(ctx context.Context, t *testctx.T) {
	dag := core.NewQuery(connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.33")))
	volume := dag.CacheVolume(rand.Text(), core.CacheVolumeOpts{Sharing: core.CacheSharingModeCopyOnWrite})
	barrier := dag.CacheVolume(rand.Text())
	base := dag.Container().From(alpineImage).WithMountedCache("/inc", volume).WithMountedCache("/barrier", barrier)
	_, err := base.WithExec([]string{"sh", "-ec", "echo seed > /inc/state"}).Sync(ctx)
	require.NoError(t, err)

	var wg sync.WaitGroup
	outs, errs := make([]string, 2), make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			// Both processes must write before either reads. A shared writable
			// directory corrupts a result; a serialized mount times out.
			script := fmt.Sprintf(`echo worker%d > /inc/state
 touch /barrier/ready%d
 n=0
 until test -e /barrier/ready%d; do
   n=$((n+1)); test "$n" -lt 200; sleep 0.05
 done
 cat /inc/state`, i, i, 1-i)
			outs[i], errs[i] = base.WithExec([]string{"sh", "-ec", script}).Stdout(ctx)
		})
	}
	wg.Wait()
	for i := range 2 {
		require.NoError(t, errs[i])
		require.Equal(t, fmt.Sprintf("worker%d\n", i), outs[i])
	}
}

func (CacheSuite) TestCopyOnWriteArtifactCache(ctx context.Context, t *testctx.T) {
	dag := core.NewQuery(connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.33")))
	volume := dag.CacheVolume(rand.Text(), core.CacheVolumeOpts{Sharing: core.CacheSharingModeCopyOnWrite})
	counter := dag.CacheVolume(rand.Text())
	base := dag.Container().From(alpineImage).
		WithMountedCache("/inc", volume).
		WithMountedCache("/counter", counter).
		WithNewFile("/source", "artifact")
	command := []string{"sh", "-ec", `echo run >> /counter/runs; mkdir -p /out; cp /source /out/result; echo updated > /inc/state`}
	build := func(ctr *core.Container, want string) {
		out, err := ctr.WithExec(command).File("/out/result").Contents(ctx)
		require.NoError(t, err)
		require.Equal(t, want, out)
	}
	build(base, "artifact")
	_, err := base.WithExec([]string{"sh", "-ec", "echo newer > /inc/state"}).Sync(ctx)
	require.NoError(t, err)
	build(base, "artifact")
	build(base.WithNewFile("/source", "changed"), "changed")
	runs, err := base.WithExec([]string{"cat", "/counter/runs"}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "run\nrun\n", runs, "state changes must not invalidate the artifact cache")
}

func (CacheSuite) TestCopyOnWriteSourceAndAliases(ctx context.Context, t *testctx.T) {
	dag := core.NewQuery(connect(ctx, t, dagger.WithVersionOverride("v1.0.0-beta.33")))
	source := dag.Directory().WithNewFile("sub/state", strings.Repeat("original", 1024)).Directory("sub")
	volume := dag.CacheVolume(rand.Text(), core.CacheVolumeOpts{Sharing: core.CacheSharingModeCopyOnWrite, Source: source, Owner: "1000:1000"})
	base := dag.Container().From(alpineImage).WithUser("1000:1000").
		WithMountedCache("/inc", volume).WithMountedCache("/alias", volume)
	out, err := base.WithExec([]string{"sh", "-ec", `test -s /inc/state; echo changed > /inc/state; cat /alias/state`}).Stdout(ctx)
	require.NoError(t, err)
	require.Equal(t, "changed\n", out, "aliases share one private fork")
	out, err = source.File("state").Contents(ctx)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("original", 1024), out, "writes must not alter the immutable seed")
}
