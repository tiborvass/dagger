package server

import (
	"context"
	"errors"
	"maps"
	"os"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/opencontainers/go-digest"

	"github.com/dagger/dagger/engine/cachevolumedir"
	"github.com/dagger/dagger/engine/remotecache"
	"github.com/dagger/dagger/engine/remotecache/protocol"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/engine/volumecopy"
)

// volumeSaver saves idle cache volumes in the background. Session teardown
// retries any uses that an early save did not cover. Both kinds of save count
// as exports so the engine cannot report itself settled while they run.
type volumeSaver struct {
	// ctx outlives each save and ends them all: it is the integration's.
	ctx      context.Context
	store    *cachevolumedir.Store
	platform string
	adapter  *RemoteCacheAdapter

	mu sync.Mutex
	// claims counts pending uses by volume ID and claim. A save only clears
	// the uses it saw before copying, even if the same session writes again.
	claims map[string]map[string]int
	// early tracks volumes taken before session end, by session and volume ID.
	// Teardown retries pending claims without counting the same use twice.
	early map[string]map[string]cachevolumedir.Identity
	// turns make the saves of one volume end one after the other, by volume ID:
	// a save builds on the state the one before it left.
	turns map[string]chan struct{}
	// A burst of short steps sharing one cache should make just one copy.
	timers map[string]*time.Timer
	slots  chan struct{}
}

func newVolumeSaver(ctx context.Context, store *cachevolumedir.Store, platform string, adapter *RemoteCacheAdapter) *volumeSaver {
	v := &volumeSaver{
		ctx:      ctx,
		store:    store,
		platform: platform,
		adapter:  adapter,
		claims:   map[string]map[string]int{},
		early:    map[string]map[string]cachevolumedir.Identity{},
		turns:    map[string]chan struct{}{},
		timers:   map[string]*time.Timer{},
		slots:    make(chan struct{}, 2),
	}
	if adapter.ledger != nil {
		store.OnIdle(v.idle)
	}
	return v
}

const volumeIdleDelay = time.Second

// idle schedules a copy after a quiet interval. Writers never wait for a
// copy slot, and a session ending during the delay can save immediately.
func (v *volumeSaver) idle(id string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if old := v.timers[id]; old != nil {
		old.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(volumeIdleDelay, func() {
		select {
		case v.slots <- struct{}{}:
			defer func() { <-v.slots }()
		case <-v.ctx.Done():
			return
		}
		v.mu.Lock()
		if v.timers[id] != timer || v.ctx.Err() != nil {
			v.mu.Unlock()
			return
		}
		delete(v.timers, id)
		ident, ok := v.takeIdleLocked(id)
		v.mu.Unlock()
		if !ok {
			return
		}
		// Leave CPU and disk bandwidth for the running build.
		share := saveShare{workers: 2, reads: minSaveReads, window: 4}
		v.start(ident, share, true)
	})
	v.timers[id] = timer
}

// takeIdleLocked and takeSession transfer uses to pending claims under the same
// lock. When teardown races a timer, exactly one takes each use.
func (v *volumeSaver) takeIdleLocked(id string) (cachevolumedir.Identity, bool) {
	ident, sessions := v.store.TakeIdleUsers(id)
	if len(sessions) == 0 {
		return cachevolumedir.Identity{}, false
	}
	// The root session owns the claim even when a nested module ran the exec.
	ledger := v.adapter.ledger
	ledger.mu.Lock()
	defer ledger.mu.Unlock()
	for _, session := range sessions {
		if v.early[session] == nil {
			v.early[session] = map[string]cachevolumedir.Identity{}
		}
		v.early[session][id] = ident
		v.addClaimLocked(id, ledger.claims[session].claim)
	}
	return ident, len(v.claims[id]) > 0
}

func (v *volumeSaver) takeSession(sessionID, claim string) []cachevolumedir.Identity {
	v.mu.Lock()
	defer v.mu.Unlock()
	early := v.early[sessionID]
	delete(v.early, sessionID)
	used := v.store.TakeUsed(sessionID)
	for _, ident := range used {
		id := ident.ID()
		delete(early, id)
		v.addClaimLocked(id, claim)
	}
	for _, ident := range early {
		used = append(used, ident)
	}
	return slices.DeleteFunc(used, func(ident cachevolumedir.Identity) bool {
		return len(v.claims[ident.ID()]) == 0
	})
}

// volumeName is the name a volume has on every engine of the platform.
func volumeName(ident cachevolumedir.Identity, platform string) protocol.VolumeName {
	return protocol.VolumeName{
		Namespace: ident.Namespace,
		Key:       ident.Key,
		Sharing:   ident.Sharing,
		Owner:     ident.Owner,
		Source:    ident.Source,
		Mergeable: ident.Mergeable,
		Platform:  platform,
	}
}

// sessionEnded starts saves for volumes the session mounted for writing,
// except volumes a service mounted for writing. A session without a claim
// starts saves only for volumes with pending claims from earlier sessions.
// It counts the saves as exports before the caller can report the end of the
// session to the ledger. The saves run in the background.
func (v *volumeSaver) sessionEnded(sessionID, claim string) {
	used := v.takeSession(sessionID, claim)
	if len(used) == 0 {
		return
	}
	// The volumes' copies share the engine's processors, and their reads share its
	// disk, and their buffers its memory.
	workers := max(2, runtime.NumCPU()/len(used))
	share := saveShare{
		workers: workers,
		reads:   max(minSaveReads, saveReadsBudget/len(used)),
		window:  max(2*workers, min(volumecopy.DefaultWindow, savePackBuffersBudget/len(used))),
	}
	for _, ident := range used {
		v.start(ident, share, false)
	}
}

// saveShare is what each of the saves that start together may use.
type saveShare struct {
	// workers is how many packs it compresses at once, reads how many files it
	// reads at once, and window how many pack buffers of volumecopy.PackRawMax
	// bytes it holds for the reads ahead of the workers.
	workers, reads, window int
}

// saveReadsBudget is how many files the saves that start together read at once,
// in all, and minSaveReads is the fewest one save reads at once, however many
// start together. A disk whose files are not in memory serves many reads at once
// much faster than one by one: copying the three volumes of a Go lint took about
// half the time with 96 reads in flight, 32 for each, than with the two reads of
// the two workers each, and about six tenths of it with 8 for each. A session
// with more than saveReadsBudget/minSaveReads volumes reads more than the budget
// in all.
//
// savePackBuffersBudget is how many pack buffers the saves that start together
// hold, in all: volumecopy.DefaultWindow for each of three saves, which is what
// was measured for three volumes. One to three saves each have DefaultWindow,
// and more share the budget. A save has at least two buffers for each of its
// workers, which keeps every worker one pack ahead, so the total can exceed the
// budget.
const (
	saveReadsBudget       = 96
	minSaveReads          = 8
	savePackBuffersBudget = 3 * volumecopy.DefaultWindow
)

func (v *volumeSaver) start(ident cachevolumedir.Identity, share saveShare, early bool) {
	a := v.adapter
	if a.stopped.Load() || !a.exports.tryBegin() {
		return
	}
	ctx, release, ok := a.paused.begin(v.ctx)
	if !ok {
		a.exports.end()
		return
	}
	run := func() {
		defer a.exports.end()
		defer release()
		v.save(ctx, ident, share, early)
	}
	if early {
		// The timer goroutine holds a background slot until the save ends.
		run()
	} else {
		go run()
	}
}

func (v *volumeSaver) addClaimLocked(id, claim string) {
	if claim == "" {
		return
	}
	if v.claims[id] == nil {
		v.claims[id] = map[string]int{}
	}
	v.claims[id][claim]++
}

// pending snapshots the number of uses to send for each claim.
func (v *volumeSaver) pending(id string) map[string]int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.claims[id])
}

// sent forgets only the uses the service accepted.
func (v *volumeSaver) sent(id string, sent map[string]int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.claims[id] == nil {
		return
	}
	for c, n := range sent {
		if v.claims[id][c] -= n; v.claims[id][c] <= 0 {
			delete(v.claims[id], c)
		}
	}
	if len(v.claims[id]) == 0 {
		delete(v.claims, id)
	}
}

func (v *volumeSaver) turn(id string) chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.turns[id] == nil {
		v.turns[id] = make(chan struct{}, 1)
	}
	return v.turns[id]
}

// save makes a copy of the volume, builds it on the volume's last, and hands
// it to the service's connection. A save that does not end well leaves the
// volume's state as it was, except one for which the service lacks an object
// of an earlier copy: the next save is then of the whole volume.
func (v *volumeSaver) save(ctx context.Context, ident cachevolumedir.Identity, share saveShare, early bool) {
	log := slog.With("key", ident.Key, "namespace", ident.Namespace, "early", early)
	turn := v.turn(ident.ID())
	select {
	case turn <- struct{}{}:
		defer func() { <-turn }()
	case <-ctx.Done():
		log.Info("saving a cache volume to the remote cache was given up before it began", "cause", context.Cause(ctx))
		return
	}

	// The claims are taken in its turn: a save that ran before it may have sent
	// them, and then this one has nothing to send.
	sending := v.pending(ident.ID())
	claims := slices.Sorted(maps.Keys(sending))
	if len(claims) == 0 {
		log.Debug("an earlier save of the cache volume sent the claims of the sessions that used it")
		return
	}

	// The pin prevents collection. Check detects a writer during the copy.
	// After that the upload reads only the completed files in scratch.
	pin, err := v.store.ReadPin(ident)
	switch {
	case errors.Is(err, cachevolumedir.ErrBusy):
		log.Info("skipping the cache volume because it has an active writer or a service mounted it for writing")
		return
	case errors.Is(err, os.ErrNotExist):
		log.Debug("the cache volume is gone; nothing to save")
		return
	case err != nil:
		log.Warn("saving a cache volume to the remote cache failed", "error", err)
		return
	}
	defer pin.Release()

	var prev *volumecopy.State
	if data, err := v.store.ReadState(ident); err == nil {
		prev, err = volumecopy.ParseState(data)
		if err != nil {
			log.Warn("the cache volume's saved state is unreadable; saving the whole volume", "error", err)
			prev = nil
		}
	}
	scratch, err := v.store.NewScratch()
	if err != nil {
		log.Warn("saving a cache volume to the remote cache failed", "error", err)
		return
	}
	defer os.RemoveAll(scratch)

	// Only the scan can tell whether the copy is of the whole volume: a state
	// of another device is not built on.
	log.Info("making a copy of a cache volume for the remote cache", "hasState", prev != nil, "workers", share.workers, "reads", share.reads, "window", share.window)
	start := time.Now()
	var progress volumecopy.Progress
	res, err := volumecopy.Save(ctx, pin.Path(), prev, volumecopy.SaveOptions{Name: ident.Key, Dir: scratch, Workers: share.workers, Reads: share.reads, Window: share.window, Progress: &progress})
	if err != nil {
		failed := []any{"error", err,
			"entries", progress.Entries.Load(), "hashedBytes", progress.HashedBytes.Load(),
			"packedRawBytes", progress.PackedRawBytes.Load(), "packedBytes", progress.PackedBytes.Load(),
			"seconds", time.Since(start).Seconds()}
		if whole, known := progress.Whole(); known {
			failed = append(failed, "whole", whole)
		}
		log.Warn("making a copy of a cache volume failed", failed...)
		return
	}
	if err := pin.Check(); err != nil {
		log.Info("discarding the copy because a step mounted the cache volume for writing while it was copied")
		return
	}
	st := res.Stats
	whole, _ := progress.Whole()
	log.Info("made a copy of a cache volume for the remote cache",
		"whole", whole, "entries", st.Entries, "files", st.Files, "changed", st.Changed, "unchanged", st.Unchanged,
		"touched", st.Touched, "deduped", st.Deduped, "unchangedCopy", res.Unchanged,
		"newObjects", st.NewObjects, "newPacks", st.NewPacks, "droppedObjects", st.Dropped,
		"hashedBytes", st.HashedBytes, "packedRawBytes", st.PackedRawBytes, "packedBytes", st.PackedBytes,
		"scanSeconds", st.Scan.Seconds(), "hashSeconds", st.Hash.Seconds(), "packSeconds", st.Pack.Seconds(),
		"seconds", time.Since(start).Seconds())

	job := &remotecache.VolumeSave{
		Copy:   protocol.VolumeCopy{Volume: volumeName(ident, v.platform), Objects: make([]protocol.VolumeObject, len(res.Objects))},
		Claims: claims,
		Files:  make(map[digest.Digest]string, len(res.New)),
		Ctx:    ctx,
	}
	for i, o := range res.Objects {
		job.Copy.Objects[i] = protocol.VolumeObject{Digest: o.Digest, Size: o.Size}
	}
	for _, o := range res.New {
		job.Files[o.Digest] = o.Path
	}
	done := make(chan error, 1)
	job.Done = func(err error) { done <- err }
	if !v.adapter.offerVolumeSave(job) {
		log.Info("no connection to the remote cache took the cache volume's copy before the engine gave up", "cause", context.Cause(ctx))
		return
	}
	// The connection ends every save it takes.
	switch err := <-done; {
	case err == nil:
		if err := v.store.WriteState(ident, res.State.Marshal()); err != nil {
			log.Warn("keeping the state of a cache volume's copy failed; the next save is of the whole volume", "error", err)
			return
		}
		v.sent(ident.ID(), sending)
	case errors.Is(err, remotecache.ErrVolumeObjectGone):
		// The copy the state describes is not the service's any more, and
		// every later save would ask for what only that copy has.
		if err := v.store.WriteState(ident, nil); err != nil {
			log.Warn("forgetting the state of a cache volume's copy failed", "error", err)
		}
	}
}

// saveSessionVolumes starts any remaining saves at session end. Without
// the remote cache the directory just forgets the session's mounts.
func (srv *Server) saveSessionVolumes(sessionID, claim string) {
	if srv.cacheVolumeDir == nil {
		return
	}
	if a := srv.remoteCacheAdapter; a != nil && a.saver != nil {
		a.saver.sessionEnded(sessionID, claim)
		return
	}
	srv.cacheVolumeDir.TakeUsed(sessionID)
}
