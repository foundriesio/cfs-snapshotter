// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

// Package snapshot provides the cfs-snapshotter implementation of containerd's
// snapshots.Snapshotter interface, for use as a containerd remote (proxy)
// snapshotter.
//
// Snapshot metadata and lifecycle state live in a bolt-backed metadata store
// under the root; each directory-backed snapshot also owns a directory under
// root/snapshots holding its overlay upper and work directories. A snapshot
// mount is one flat overlay assembled by walking the parent chain: committed
// ancestors' upper directories stack as lowers, and the walk stops at the
// first image chain snapshot, whose data plane — the image's read-only EROFS
// metadata mount, with the ocicfs object directory stacked below it as a
// data-only lower, verified by fs-verity when the store runs with it — is the
// base lower. The snapshot's own upper receives its writes. Image content
// reaches the ocicfs store one of two ways: it is put there out of band, in
// which case preloaded mode answers admitted unpack handshakes as if the
// content were already present locally, or the runtime fetches it and the
// snapshotter ingests each layer through containerd's diff API as the
// unpacker applies it (see the calling contract below).
//
// # Calling contract
//
// Two callers drive this interface, distinguishable by request shape.
//
// Image unpack (containerd's unpacker, on behalf of an image pull) walks the
// layers bottom-up. For each layer i it asks whether the cumulative chain
// 1..i already exists as a committed snapshot and, if not, prepares and
// populates it:
//
//	Stat(chainID(1..i))                              -> ErrNotFound
//	Prepare(key="<ns>/extract-<rnd> <chainID(1..i)>",
//	        parent=chainID(1..i-1),
//	        labels["containerd.io/snapshot.ref"]=chainID(1..i))
//	  ... the caller fetches the layer and hands it, with the mounts, to
//	      the differ's Apply ...
//	Commit(name=chainID(1..i), key=<the extract key>)
//	Stat(chainID(1..i))                              -> confirmation
//
// Committed layer snapshots are always named by the cumulative chainID of
// layers 1..i, never by a single layer's digest, so the last handshake of a
// pull carries the whole image's chainID.
//
// The snapshot.ref label marks a Prepare as this handshake: it names the
// committed snapshot the unpacker actually wants. A snapshotter that can
// produce that snapshot without the caller fetching anything answers
// ErrAlreadyExists, which skips the fetch/apply/Commit round for that layer.
// A caller honoring that answer can skip layer fetches; it still downloads
// image metadata (index, manifest, config, etc.). The mounts the container
// flow later receives compose the image's EROFS metadata and ocicfs objects
// as the base of one flat overlay (see mounts).
//
// A snapshotter that stages its pulls instead answers the handshake with a
// staging snapshot: a metadata record whose one mount is a placeholder no
// kernel can mount. Only this snapshotter's own differ (see Apply) consumes
// it, feeding the fetched layer straight from containerd's content store into
// the ocicfs store's build of the image; a containerd that routes the layer to
// another differ fails at the placeholder instead of extracting into nothing.
// Commit then files the record; the chain's last Apply, finishing the build,
// pins the image, and its Commit files the labels that name that hold.
//
// Archive loads identify each layer chain through an extract key. Prepare
// creates a staging snapshot in either mode; Apply reuses stored chains
// and, in admit-any mode, builds missing images from the content store.
// Prefix matches leave staging records. If later used as a container's
// image, such a record must first adopt or build an image ending there.
//
// Container creation (the docker daemon, via containerd) prepares two
// snapshots on top of the image's full chain:
//
//	Prepare(key=<id>-init, parent=chainID(1..n))     -> mounts
//	  ... docker seeds runtime files: /etc/hostname, /etc/hosts, ... ...
//	Commit(name=<id>-init, key=<id>-init)
//	Prepare(key=<id>, parent=<id>-init)              -> the rootfs mounts
//
// The committed init layer keeps those runtime files out of both the image
// and the container's own diff. Neither call carries snapshot.ref: the
// absence of that label is what separates a snapshot somebody will mount and
// write to from unpack bookkeeping.
//
// Around both flows, Stat, Usage, and Walk serve size accounting,
// parent-chain resolution, and the metadata garbage collector — Stat in
// particular fires repeatedly per committed name — and Remove tears
// snapshots down children-first.
package snapshot

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/containerd/containerd/v2/core/diff"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/core/snapshots/storage"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/errdefs"
	"github.com/containerd/log"
	"github.com/foundriesio/ocicfs/pkg/ocicfs"
	"github.com/moby/sys/mountinfo"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sys/unix"

	"github.com/containerd/continuity/fs"

	"github.com/foundriesio/cfs-snapshotter/internal/selinux"
)

// intermediateSnapshotLabel marks a Prepare call as the unpack handshake: its
// value is the name (a cumulative chainID) under which the caller wants the
// layer chain to exist as a committed snapshot. Such snapshots are
// intermediate — they are only ever parents of other snapshots, never mounted
// themselves — and start out virtual: pure metadata records whose data plane
// is mounted only if and when a descendant snapshot needs the image.
//
// imageRefLabel carries the image reference the runtime pulled. The handshake
// admits a layer chain only when this reference resolves to a locally stored
// image containing that chain, so a pull of an image the store does not hold
// is declined at pull time instead of being silently answered.
//
// manifestDigestLabel carries the digest of the manifest the runtime resolved
// the reference to. It is the trust anchor a staged chain is built against: the
// reference names the image, the digest fixes which image it is.
//
// chainMemberLabel marks a snapshot as standing for a layer chain of an image
// in the ocicfs store. It is what ends a mount's parent walk: the labeled
// snapshot's image is the base of the overlay, so nothing below it is
// consulted.
//
// stagingLabel marks a snapshot of a staged pull: a metadata record whose
// layer reaches the ocicfs store through the differ rather than through a
// directory of its own, and whose only mount is the staging placeholder.
//
// leafLabel marks a staging record whose layer is the image's last. The
// differ writes it once it has resolved the layer against the manifest, so
// Commit learns it pins the image from the record alone, without reading
// anything.
//
// rootDigestLabel records the root digest a snapshot's image is held under, so
// the hold is released against the digest that was taken rather than against a
// reference a tag may have moved in the meantime.
//
// holderLabel records the holder name the record took that hold under, so a
// record releases its own hold and not another record's.
//
// The last five are private to this snapshotter. containerd hands a backend
// Commit the containerd.io/snapshot.ref label and the containerd.io/snapshot/*
// prefix and drops everything else, so Commit carries them over from the
// active record itself.
const (
	intermediateSnapshotLabel = "containerd.io/snapshot.ref"
	imageRefLabel             = "containerd.io/snapshot/cri.image-ref"
	manifestDigestLabel       = "containerd.io/snapshot/cri.manifest-digest"
	privateLabelPrefix        = "io.foundries.cfs/"
	chainMemberLabel          = privateLabelPrefix + "chain-member"
	stagingLabel              = privateLabelPrefix + "staging"
	leafLabel                 = privateLabelPrefix + "leaf"
	rootDigestLabel           = privateLabelPrefix + "root-digest"
	holderLabel               = privateLabelPrefix + "holder"
)

// RecordHolder names the ocicfs hold a single snapshot record takes. Every
// image the snapshotter hands containerd a record for is held until containerd
// forgets that record, so an ocicfs remove cannot take content away from
// underneath a runtime that is counting on it. One name per record, rather than
// one for the snapshotter, is what keeps two records standing for the same
// image independent: each takes its own hold, and the image is let go only once
// the last of them is removed.
//
// The name is a hash of the record name rather than the name itself because a
// holder may only carry [a-z0-9._-], and every record containerd names carries
// a path separator and a digest colon. The record keeps the result in
// holderLabel, so a release names the hold that record took rather than
// re-deriving it. It is exported for the registration command, which checks
// that the record of an image's last layer chain holds an image.
func RecordHolder(name string) string {
	return fmt.Sprintf("%s%x", holderPrefix, sha256.Sum256([]byte(name)))
}

// HeldImage returns the root digest and the holder name of the hold a
// snapshot record with these labels owns. Both are empty for a record that
// owns none.
func HeldImage(labels map[string]string) (root, holder string) {
	return labels[rootDigestLabel], labels[holderLabel]
}

// holderPrefix starts every holder name this snapshotter takes, so a holder
// of its own can be told from an agent's when holds are reconciled at
// startup.
const holderPrefix = "cfs-"

// gcRetryInterval paces the collections retried after the ocicfs store
// reported itself busy.
var gcRetryInterval = 30 * time.Second

// snapshotter is the cfs-snapshotter implementation of snapshots.Snapshotter.
type snapshotter struct {
	// root is the snapshotter's root directory.
	root string
	// objectsDir is the ocicfs store's backing-object directory.
	objectsDir string
	// ms is the bolt-backed metadata store holding snapshot records.
	ms *storage.MetaStore
	// engine provides access to images in the local ocicfs store.
	engine engineAPI
	// blobs reads image blobs out of containerd's content store, the source a
	// staged chain is built from.
	blobs *contentBlobs
	// mounted reports whether a path is a mount point; it is mountinfo.Mounted
	// in production and is replaced in tests.
	mounted func(string) (bool, error)
	// updateInfo writes a record's labels inside a transaction; it is
	// storage.UpdateInfo in production and is replaced in tests.
	updateInfo func(context.Context, snapshots.Info, ...string) (snapshots.Info, error)
	// admitAny stages every pull instead of admitting only images
	// already in the ocicfs store.
	admitAny bool
	// verityRequired reports whether the ocicfs store runs with fs-verity;
	// a snapshot's overlay requires it on the store's objects only then.
	verityRequired bool
	// upperLabel is the SELinux label an active snapshot's upper directory
	// gets (see labelUpper), or "" to leave it with the label it inherits.
	upperLabel string
	// setFileLabel sets a file's SELinux label; it is selinux.SetFileLabel
	// in production and is replaced in tests.
	setFileLabel func(path, label string) error
	// mountMu serializes shared chain mount creation and teardown.
	mountMu sync.Mutex
	// promoteMu serializes the promotion of recorded chains into chain
	// members (see promoteStagedRecord): a promotion builds an image, and
	// two callers reaching one record must publish one image, not two. It
	// serializes the rebuild of an image the store lost (see restoreImage)
	// the same way.
	promoteMu sync.Mutex
	// builds are the image builds in progress, one per staged pull, each
	// fed a layer at a time as the differ applies the chain. buildMu guards
	// the map and the start of a build, and is released before a build is
	// fed: a blocked ingest holds up nothing but its own pull, while a pull
	// still starting its build holds up every other pull's map access. It is
	// never held across a write transaction, for the reason given at mounts.
	buildMu sync.Mutex
	builds  map[buildKey]*openBuild
	// finishing are the builds whose last layer is being applied, keyed by
	// that layer's staging snapshot: out of builds, so a duplicate pull
	// reaching the leaf starts a build of its own, but findable by the
	// record containerd removes if it unwinds the pull meanwhile. buildMu
	// guards it too.
	finishing map[string]*openBuild
	// dirty records that a hold was released, or a build ended, since the
	// store was last collected, so a collection has something to reclaim.
	// Collections run under reclaimMu — from Cleanup, on containerd's cycle,
	// and from the reclaim goroutine — on lifetime, the context Close
	// cancels before it waits for that goroutine. Neither channel is ever
	// closed: kick wakes the goroutine to collect now, retry to collect once
	// the interval has passed after a busy store.
	//
	// releases counts the holds Remove has released, and covered is the count
	// the last completed collection had seen when it began, so a cleanup with
	// no release left to cover returns without waiting for a collection that
	// is running for another reason.
	reclaimMu sync.Mutex
	dirty     atomic.Bool
	releases  atomic.Uint64
	covered   atomic.Uint64
	kick      chan struct{}
	retry     chan struct{}
	lifetime  context.Context
	cancel    context.CancelFunc
	wg        sync.WaitGroup
}

// Compile-time assertion that *snapshotter collects on containerd's cleanup
// cycle.
var _ snapshots.Cleaner = (*snapshotter)(nil)

// Compile-time assertion that *snapshotter satisfies the containerd interface.
var _ snapshots.Snapshotter = (*snapshotter)(nil)

// Snapshotter is what NewSnapshotter returns: containerd's snapshotter
// interface and the differ that applies a staged pull's layers, served by
// one object because the differ works on the snapshotter's own records.
type Snapshotter interface {
	snapshots.Snapshotter
	snapshots.Cleaner
	diff.Applier
}

// ErrPrerequisites marks a failure whose cause is an unmet runtime
// prerequisite — a host or containerd misconfiguration an administrator must
// fix — rather than a fault in the snapshotter. The daemon exits with a
// dedicated status on it, which the packaged unit excludes from automatic
// restart so the service lands in the failed state until the fix and a
// manual restart.
var ErrPrerequisites = errors.New("runtime prerequisites not met")

// Config is the snapshotter's configuration.
type Config struct {
	// Root is the snapshotter's own root directory.
	Root string
	// OcicfsRoot is the root of the ocicfs store the images are served from.
	OcicfsRoot string
	// AdmitAny selects admission for new labeled unpack handshakes. False
	// requires the named image and chain in the ocicfs store. True stages
	// the pull even if the image is stored, ingesting runtime-fetched layers.
	// Archive loads reuse stored chains in either mode; true also permits
	// building missing loaded images from containerd's content store.
	// Cached snapshots can bypass admission; this is not a config allowlist.
	AdmitAny bool
	// ContainerdAddress is the address of containerd's gRPC socket, whose
	// content store the layers of a staged pull are read back from.
	ContainerdAddress string
	// IngestWorkers is the number of layers the ocicfs store ingests at once
	// across every staged pull in progress. 0 selects ocicfs's default.
	IngestWorkers int
}

// NewSnapshotter returns a Snapshotter configured by cfg, serving composefs
// images from the ocicfs store at cfg.OcicfsRoot.
func NewSnapshotter(ctx context.Context, cfg Config) (Snapshotter, error) {
	// The root is checked before the ocicfs store is opened and probed, so a
	// configuration error is reported as one, without touching the store.
	root := cfg.Root
	if root == "" {
		return nil, fmt.Errorf("cfs snapshotter: root directory must not be empty: %w", errdefs.ErrInvalidArgument)
	}
	if strings.ContainsAny(root, ":,") {
		return nil, fmt.Errorf("cfs snapshotter: root directory must not contain ':' or ',' (paths under it become overlay mount options): %w", errdefs.ErrInvalidArgument)
	}
	engine, err := ocicfs.New(ocicfs.Config{Root: cfg.OcicfsRoot, IngestWorkers: cfg.IngestWorkers})
	if err != nil {
		return nil, fmt.Errorf("create ocicfs engine: %w", err)
	}
	// Both modes mount from the ocicfs store, and a store this build cannot
	// run fails every mount; admit-any mode also builds every pull into the
	// store, so a host missing mkcomposefs fails every pull. Refusing to
	// start reports the misconfiguration at install time instead of at the
	// first image. Preloaded mode builds nothing locally and needs no
	// mkcomposefs.
	err = engine.PreflightStore()
	if cfg.AdmitAny {
		err = errors.Join(engine.PreflightTools(), err)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrPrerequisites, err)
	}
	return newSnapshotter(ctx, cfg, engine, upperLabel(ctx))
}

// upperLabel returns the SELinux label for the upper directories of active
// snapshots: the file entry of lxc_contexts, the label for writable container
// content. It returns "" when SELinux is disabled, or, with a warning, when
// the configured policy defines no such label.
func upperLabel(ctx context.Context) string {
	label, err := selinux.ContainerLabel(selinux.File)
	if err != nil {
		log.G(ctx).WithError(err).Warn("cfs snapshotter: no SELinux label for container content; snapshot upper directories keep the label of the snapshotter's root")
		return ""
	}
	return label
}

func newSnapshotter(ctx context.Context, cfg Config, engine engineAPI, upperLabel string) (*snapshotter, error) {
	root := cfg.Root
	objectsDir, err := engine.ObjectsDir()
	if err != nil {
		return nil, fmt.Errorf("cfs snapshotter: resolve ocicfs object directory: %w", err)
	}
	if strings.ContainsAny(objectsDir, ":,") {
		return nil, fmt.Errorf("cfs snapshotter: ocicfs object directory must not contain ':' or ',' (it becomes an overlay mount option): %w", errdefs.ErrInvalidArgument)
	}
	verityRequired, err := engine.VerityRequired()
	if err != nil {
		return nil, fmt.Errorf("cfs snapshotter: determine whether the ocicfs store runs with fs-verity: %w", err)
	}
	if !verityRequired {
		log.G(ctx).Warn("cfs snapshotter: ocicfs store runs without fs-verity; container mounts do not verify object contents")
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, fmt.Errorf("cfs snapshotter: create root: %w", err)
	}
	ms, err := storage.NewMetaStore(filepath.Join(root, "metadata.db"))
	if err != nil {
		return nil, fmt.Errorf("cfs snapshotter: open metadata store: %w", err)
	}
	if err := os.Mkdir(filepath.Join(root, "snapshots"), 0700); err != nil && !os.IsExist(err) {
		return nil, fmt.Errorf("cfs snapshotter: create snapshots dir: %w", err)
	}
	lifetime, cancel := context.WithCancel(context.Background())
	s := &snapshotter{
		root:           root,
		objectsDir:     objectsDir,
		ms:             ms,
		engine:         engine,
		blobs:          newContentBlobs(cfg.ContainerdAddress),
		mounted:        mountinfo.Mounted,
		updateInfo:     storage.UpdateInfo,
		admitAny:       cfg.AdmitAny,
		verityRequired: verityRequired,
		upperLabel:     upperLabel,
		setFileLabel:   selinux.SetFileLabel,
		builds:         make(map[buildKey]*openBuild),
		finishing:      make(map[string]*openBuild),
		kick:           make(chan struct{}, 1),
		retry:          make(chan struct{}, 1),
		lifetime:       lifetime,
		cancel:         cancel,
	}
	// A previous run may have left holds behind — a build finished but never
	// committed, a record that never landed — and the flag that says there is
	// something to collect does not survive a restart; reconcile, then have
	// the first collection run unconditionally.
	if err := s.reconcileHolds(ctx); err != nil {
		log.G(ctx).WithError(err).Error("cfs snapshotter: cannot reconcile the store's holds; leaked holds stay until the next start")
	}
	s.dirty.Store(true)
	s.wg.Add(1)
	go s.reclaim()
	return s, nil
}

// reconcileHolds releases every hold this snapshotter took that no record of
// its owns any more. The records are the intent: a committed leaf carries the
// root its image is held as and the holder it is held under, and so does the
// staging record of a leaf applied but not yet committed; a hold of this
// snapshotter's that no record names by both was stranded by a crash between
// the hold and its record, or by a build that finished for a pull the runtime
// then dropped. A record owns one root under its holder, never the holder
// as such: a pull's own build and a stored image adopted at its first layer
// hold two roots under one holder name, and dropping either must not keep
// the other's hold. Holders that are not this snapshotter's are left alone.
func (s *snapshotter) reconcileHolds(ctx context.Context) error {
	type hold struct{ root, holder string }
	owned := map[hold]struct{}{}
	err := s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		return storage.WalkInfo(ctx, func(_ context.Context, info snapshots.Info) error {
			if holder := info.Labels[holderLabel]; holder != "" {
				owned[hold{root: info.Labels[rootDigestLabel], holder: holder}] = struct{}{}
			}
			return nil
		})
	})
	// A fresh record store has no snapshots bucket yet: no record owns any
	// hold, so every hold of this snapshotter's is released.
	if err != nil && !errdefs.IsNotFound(err) {
		return fmt.Errorf("walk snapshot records: %w", err)
	}
	held, err := s.engine.Holds(ctx)
	if err != nil {
		return err
	}
	for root, holders := range held {
		for _, holder := range holders {
			if !strings.HasPrefix(holder, holderPrefix) {
				continue
			}
			if _, ok := owned[hold{root: root.String(), holder: holder}]; ok {
				continue
			}
			log.G(ctx).WithFields(log.Fields{"digest": root, "holder": holder}).
				Info("cfs snapshotter: releasing a hold no snapshot record owns")
			s.releaseHold(ctx, root.String(), holder)
		}
	}
	return nil
}

// Cleanup collects the ocicfs store once the runtime has dropped an image.
// containerd calls it at the end of each of its own collection cycles, after
// the Remove of every record that cycle pruned, and — for an image removal
// the client asked to be synchronous, as docker's is — waits for it, so the
// collection is attempted before the client's command returns. A busy
// store defers collection; other collection failures are returned. The
// collection runs on the snapshotter's own context: the RPC's only waits.
// A cycle that released no hold since the last completed collection, such as
// a container's removal, returns at once instead of waiting for a collection
// the snapshotter is running for another reason.
func (s *snapshotter) Cleanup(ctx context.Context) error {
	log.G(ctx).Trace("cfs snapshotter: cleanup")
	if s.covered.Load() >= s.releases.Load() {
		return nil
	}
	return s.collect()
}

// collectSoon marks the store to be collected and wakes the reclaim
// goroutine to do it. A build that failed or was abandoned is what calls
// it. The files a finished build wrote which its image does not reference
// wait for the next collection, whatever requests it.
func (s *snapshotter) collectSoon() {
	s.dirty.Store(true)
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// collect runs one collection of the ocicfs store if a hold was released, or
// a build failed, since the last one. A store busy with a pull, hold or mount
// defers the collection to the reclaim goroutine — the removal that made it
// necessary has already happened, only the reclaiming waits — while any
// other failure is reported and not retried: a store the collector cannot
// enumerate fails the same way every time, and is fixed by hand, not by
// re-walking it.
func (s *snapshotter) collect() error {
	s.reclaimMu.Lock()
	defer s.reclaimMu.Unlock()
	if !s.dirty.Swap(false) {
		return nil
	}
	releases := s.releases.Load()
	report, err := s.engine.GC(s.lifetime)
	switch {
	case errors.Is(err, ocicfs.ErrStoreBusy):
		s.dirty.Store(true)
		select {
		case s.retry <- struct{}{}:
		default:
		}
		log.L.WithError(err).Debug("cfs snapshotter: store busy, collection deferred")
		return nil
	case s.lifetime.Err() != nil:
		return nil
	case err != nil:
		s.covered.Store(releases)
		log.L.WithError(err).Error("cfs snapshotter: store collection failed")
		return fmt.Errorf("collect the ocicfs store: %w", err)
	}
	s.covered.Store(releases)
	entry := log.L.WithFields(log.Fields{
		"objects":    report.ObjectsRemoved,
		"bytes":      report.BytesFreed,
		"bindings":   report.BindingsRemoved,
		"in_use":     report.InUseSkipped,
		"candidates": report.Candidates,
		"inventory":  report.InventoryDuration,
		"mark_sweep": report.MarkSweepDuration,
	})
	if report.ObjectsRemoved > 0 || report.BindingsRemoved > 0 {
		entry.Info("cfs snapshotter: collected the store")
	} else {
		entry.Debug("cfs snapshotter: collected the store")
	}
	return nil
}

// reclaim is the collector's goroutine: it runs the first collection of the
// snapshotter's life, then one on every kick, and one after each interval a
// collection asked for by finding the store busy. It exits when the
// snapshotter closes.
func (s *snapshotter) reclaim() {
	defer s.wg.Done()
	_ = s.collect()
	for {
		select {
		case <-s.lifetime.Done():
			return
		case <-s.kick:
		case <-s.retry:
			select {
			case <-s.lifetime.Done():
				return
			case <-time.After(gcRetryInterval):
			}
		}
		_ = s.collect()
	}
}

// engineAPI is the subset of ocicfs.Engine the snapshotter uses: reading the
// local store (Inspect, ObjectsDir), mounting an image chain from it
// (MountChain, Unmount), building an image out of layers the runtime fetches
// (NewBuild), pinning what it hands containerd for as long as containerd
// references it (Hold, Release, and Holds to reconcile them at startup), and
// reclaiming what nothing pins any more (GC). Building happens in the
// differ's Apply, a layer at a time as the runtime fetches the chain, and in
// a container's Prepare or Mounts for a chain the runtime recorded without
// ever having it built, or whose image the store lost, whole from the
// runtime's content store; neither ever reaches for content over the network.
// Publish and Remove are deliberately excluded — the snapshotter publishes
// nothing and forgets nobody's reference — so snapshotter code cannot
// casually reach for them: the one thing that deletes image data is the
// collector, which reclaims only what no reference and no hold wants. The
// narrow surface is also the seam the tests fake.
type engineAPI interface {
	Inspect(ctx context.Context, ref string) (*ocicfs.ImageInfo, error)
	List(ctx context.Context) ([]ocicfs.Image, error)
	NewBuild(ctx context.Context, ref string, opts ...ocicfs.PullOption) (ocicfs.Build, error)
	Hold(ctx context.Context, ref, holder string) error
	Release(ctx context.Context, ref, holder string) error
	Holds(ctx context.Context) (map[digest.Digest][]string, error)
	MountChain(ctx context.Context, chainID, target string, opts ...ocicfs.MountOption) error
	Unmount(ctx context.Context, target string) error
	ObjectsDir() (string, error)
	VerityRequired() (bool, error)
	GC(ctx context.Context, opts ...ocicfs.GCOption) (*ocicfs.GCReport, error)
}

// Stat returns the info for an active or committed snapshot by key. It is the
// hottest read on the interface: the unpacker probes each chainID before its
// Prepare handshake and confirms it after, usage accounting re-resolves every
// chain member, and any parent-chain walk re-Stats each ancestor — so one
// committed name is Stat'd many times over its life. It must stay a cheap
// metadata lookup.
func (s *snapshotter) Stat(ctx context.Context, key string) (info snapshots.Info, err error) {
	log.G(ctx).WithField("key", key).Trace("cfs snapshotter: stat")
	err = s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		_, info, _, err = storage.GetInfo(ctx, key)
		return err
	})
	if err != nil {
		return snapshots.Info{}, err
	}
	return info, nil
}

// Update modifies the labels and timestamps of an existing snapshot's info. The
// fieldpaths, when given, restrict which fields are written. In practice the
// caller is containerd's garbage collector flipping retention labels
// (containerd.io/gc.*) on committed snapshots.
//
// The snapshotter's own labels survive the update on their own account: the
// caller strips labels outside the containerd.io namespace from the map it
// hands down, so a whole-map label write would silently take this
// snapshotter's markers off the record — and with them the classification its
// mounts depend on. Whatever the update leaves missing of the record's prior
// private labels is put back.
func (s *snapshotter) Update(ctx context.Context, info snapshots.Info, fieldpaths ...string) (_ snapshots.Info, err error) {
	log.G(ctx).WithFields(log.Fields{
		"name":       info.Name,
		"kind":       info.Kind,
		"labels":     info.Labels,
		"fieldpaths": fieldpaths,
	}).Trace("cfs snapshotter: update")
	err = s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		_, prior, _, err := storage.GetInfo(ctx, info.Name)
		if err != nil {
			return err
		}
		info, err = storage.UpdateInfo(ctx, info, fieldpaths...)
		if err != nil {
			return err
		}
		restore := snapshots.Info{Name: info.Name, Labels: info.Labels}
		var lost []string
		for k, v := range privateLabels(prior.Labels) {
			if _, ok := info.Labels[k]; ok {
				continue
			}
			if restore.Labels == nil {
				restore.Labels = map[string]string{}
			}
			restore.Labels[k] = v
			lost = append(lost, "labels."+k)
		}
		if len(lost) == 0 {
			return nil
		}
		info, err = storage.UpdateInfo(ctx, restore, lost...)
		return err
	})
	if err != nil {
		return snapshots.Info{}, err
	}
	return info, nil
}

// Usage reports the disk usage of the snapshot identified by key. An active
// snapshot is measured from its directory. A committed one is priced from what
// it actually costs now rather than from what it cost when it was committed,
// because neither figure can be rewritten afterwards: a snapshot standing for
// an image costs that image's composefs blob, and a staged record, whose
// layer lives in the ocicfs store, costs nothing. Only a record that is
// neither — a container's own layer — reports the usage recorded at commit
// time. After an unpack the caller queries every member of the image's chain
// in turn to price the image, so a Usage(chainID)+Stat(chainID) pair per
// layer is the normal post-pull pattern.
func (s *snapshotter) Usage(ctx context.Context, key string) (usage snapshots.Usage, err error) {
	log.G(ctx).WithField("key", key).Trace("cfs snapshotter: usage")
	var (
		id   string
		info snapshots.Info
	)
	err = s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		id, info, usage, err = storage.GetInfo(ctx, key)
		return err
	})
	if err != nil {
		return snapshots.Usage{}, err
	}
	if info.Labels[stagingLabel] != "" {
		return snapshots.Usage{}, nil
	}
	dir := s.getSnapshotDir(id)
	if info.Kind == snapshots.KindActive {
		du, err := fs.DiskUsage(ctx, dir)
		if err != nil {
			return snapshots.Usage{}, err
		}
		return snapshots.Usage(du), nil
	}
	if root := info.Labels[rootDigestLabel]; root != "" {
		image, err := s.engine.Inspect(ctx, root)
		if err != nil {
			return snapshots.Usage{}, fmt.Errorf("inspect image %s to price snapshot %q: %w", root, key, err)
		}
		return snapshots.Usage{Size: image.Composefs.Size}, nil
	}
	if !pathExists(filepath.Join(dir, "upper")) {
		return snapshots.Usage{}, nil
	}
	return usage, nil
}

// Mounts returns the mounts for the snapshot identified by key. Consumers
// re-fetch mount specs rather than caching what Prepare returned — a runtime
// typically calls Mounts just before starting a container — so the specs must
// stay reproducible for the lifetime of the snapshot.
func (s *snapshotter) Mounts(ctx context.Context, key string) ([]mount.Mount, error) {
	log.G(ctx).WithField("key", key).Trace("cfs snapshotter: mounts")
	return s.mounts(ctx, key)
}

// Prepare records a new active snapshot under key, descending from parent,
// and returns its mounts. Both call shapes from the package contract land
// here, and the snapshot.ref label decides the work: a handshake Prepare for
// a layer chain the ocicfs store holds needs only a metadata record — created
// and committed virtually in one transaction, no directory ever provisioned —
// and is answered with ErrAlreadyExists instead of mounts; one for a chain
// the store does not hold is declined. Where staging is allowed, every
// handshake instead gets a staging snapshot — a record with the placeholder
// mount the differ applies the layer through — whether or not the store
// holds its image. The unlabeled handshake of a client-side unpack, known by
// its key alone, gets a staging snapshot in either mode. Everything else gets
// a directory-backed active snapshot and overlay mounts composing the image
// metadata, the ocicfs objects, the uppers of its committed ancestors, and
// its own upper (see mounts).
func (s *snapshotter) Prepare(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	log.G(ctx).WithFields(log.Fields{"key": key, "parent": parent}).
		WithFields(optFields(opts)).Trace("cfs snapshotter: prepare")
	var base snapshots.Info
	for _, opt := range opts {
		if err := opt(&base); err != nil {
			return nil, fmt.Errorf("prepare options: %w", err)
		}
	}

	if name, ok := base.Labels[intermediateSnapshotLabel]; ok {
		// This Prepare is one step of the image-unpack handshake: while a
		// pull walks the layers bottom-up, the unpacker prepares a throwaway
		// snapshot per layer, labeled with the name (the cumulative chainID)
		// it wants that layer chain to exist under, before fetching the
		// layer. Committing the intermediate virtual snapshot under that name
		// and answering ErrAlreadyExists tells the caller the chain is
		// already present locally: it skips the layer's fetch, apply, and
		// commit, and moves on to the next layer — the nil mounts are never
		// looked at. This answer, repeated per layer, is how a pull against
		// pre-fetched content completes with zero layer downloads; the caller
		// still fetches the image metadata (index, manifest, config, etc.).
		err := s.createAndCommitIntermediateVirtualSnapshot(ctx, key, parent, name, base.Labels, opts)
		if !errors.Is(err, errStagePull) {
			return nil, err
		}
		// This daemon stages its pulls, so this Prepare instead returns a
		// staging snapshot — the handshake's "not present" answer: the
		// caller then fetches the layer, hands it to the differ, and
		// commits the record itself.
		return s.createStagingSnapshot(ctx, key, parent,
			append(opts, snapshots.WithLabels(map[string]string{stagingLabel: "true"})))
	}

	if chainID, ok := unpackChainID(key); ok {
		// The extract key identifies the chain for an archive layer. It is
		// staged in either mode, and Apply decides whether the chain can be
		// used. ErrAlreadyExists here would make the unpacker retry forever
		// with new keys.
		return s.createStagingSnapshot(ctx, key, parent,
			append(opts, snapshots.WithLabels(map[string]string{
				stagingLabel:              "true",
				intermediateSnapshotLabel: chainID,
			})))
	}

	// Everything else asks for a real writable snapshot whose mounts will
	// actually be executed, for example docker's init layer or the
	// container rootfs.
	return s.createSnapshot(ctx, snapshots.KindActive, key, parent, opts)
}

// unpackChainID parses the SHA-256 chain ID from an
// "extract-<unique> <chainID>" key, ignoring any namespace path prefix.
func unpackChainID(key string) (string, bool) {
	name := key[strings.LastIndex(key, "/")+1:]
	unique, chain, ok := strings.Cut(name, " ")
	if !ok || !strings.HasPrefix(unique, "extract-") {
		return "", false
	}
	d, err := digest.Parse(chain)
	if err != nil || d.Algorithm() != digest.SHA256 {
		return "", false
	}
	return d.String(), true
}

// View records a new read-only snapshot under key, descending from parent, and
// returns its mounts. Views are how a caller inspects committed content
// without creating a writable layer — containerd's differ and image export
// use them; the container flows never do.
func (s *snapshotter) View(ctx context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	log.G(ctx).WithFields(log.Fields{"key": key, "parent": parent}).
		WithFields(optFields(opts)).Trace("cfs snapshotter: view")
	return s.createSnapshot(ctx, snapshots.KindView, key, parent, opts)
}

// Commit moves the active snapshot identified by key to a committed snapshot
// named name, recording its disk usage. The name encodes who is committing:
// the unpacker commits an applied layer under its cumulative chainID, and
// the docker daemon commits the init layer it populated under
// <container-id>-init so it can parent the container rootfs on it. A
// committed snapshot is immutable and exists to be a parent. The
// snapshotter's own labels move across with it: the caller passes on only the
// labels containerd defines, so a marker this snapshotter put on the active
// record would otherwise be lost exactly when the record becomes something
// other snapshots descend from.
//
// Committing a staged snapshot files the record of a layer the differ has
// already fed into the ocicfs store. containerd calls it inside its own
// metadata transaction, so everything it needs is on the record: the chain
// it stands for is its snapshot.ref label — never the name, which is
// containerd's own bookkeeping — and whether that chain is an image's last
// is the leaf marker the differ left: the pull's own image at its last
// layer, or an image the store already held whole at that chain and the
// differ adopted. Every other record is filed as it stands; a marked one
// becomes an image chain member — from which instant a mount over it
// composes the image — carrying the image's identity and the holder it is
// held under, both left on the staging record by the differ. The hold keeps
// the image for as long as containerd references the record, which releases
// it when removed; Commit itself touches the store not at all. A staged Commit needs
// no build to be open: after a restart between a layer's Apply and its
// Commit, the next Apply starts a build that catches up from the content
// store.
func (s *snapshotter) Commit(ctx context.Context, name, key string, opts ...snapshots.Opt) error {
	log.G(ctx).WithFields(log.Fields{"name": name, "key": key}).
		WithFields(optFields(opts)).Trace("cfs snapshotter: commit")
	var labels map[string]string
	err := s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		_, info, _, err := storage.GetInfo(ctx, key)
		labels = info.Labels
		return err
	})
	if err != nil {
		return err
	}
	if labels[stagingLabel] == "" {
		return s.commitRecord(ctx, name, key, nil, opts)
	}

	start := time.Now()
	leaf := labels[leafLabel] != ""
	var private map[string]string
	if leaf {
		private = map[string]string{
			chainMemberLabel: "true",
			rootDigestLabel:  labels[rootDigestLabel],
			holderLabel:      labels[holderLabel],
		}
	}
	if err := s.commitRecord(ctx, name, key, private, opts); err != nil {
		return err
	}
	log.G(ctx).WithFields(log.Fields{
		"name":    name,
		"chain":   labels[intermediateSnapshotLabel],
		"leaf":    leaf,
		"elapsed": time.Since(start).Seconds(),
	}).Info("cfs snapshotter: committed staged layer")
	return nil
}

// Remove abandons the snapshot identified by key, dropping its metadata record
// and the snapshot directory. The directory is renamed out of the way inside
// the transaction so a failure can restore it. Removal is driven by
// containerd's garbage collector children-first — a container's rootfs
// snapshot goes before its init layer, and image chains unwind leaf-first
// once no image references them.
//
// A record that pinned an image in the ocicfs store releases it here, against
// the root digest and the holder name the record itself carries rather than any
// reference that may have moved since. The release names that record's own
// hold, so removing a record that never took one, or one of several records
// standing for the same image, leaves the other holds in place; the image is
// let go once containerd has forgotten the last of them. A staged record of a
// pull still in progress belongs to a pull the runtime is unwinding, and its
// build is abandoned along with it (see closeStagedBuild); the last layer's
// staging record carries the holder its build holds the image under, so an
// image finished but never committed is released the same way.
func (s *snapshotter) Remove(ctx context.Context, key string) (err error) {
	log.G(ctx).WithField("key", key).Trace("cfs snapshotter: remove")
	var (
		renamed, path string
		labels        map[string]string
		restore       bool
	)
	err = s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		_, info, _, err := storage.GetInfo(ctx, key)
		if err != nil {
			return fmt.Errorf("failed to get snapshot info: %w", err)
		}
		labels = info.Labels
		id, _, err := storage.Remove(ctx, key)
		if err != nil {
			return fmt.Errorf("failed to remove: %w", err)
		}
		path = s.getSnapshotDir(id)
		// path may not exist: virtual snapshots (see
		// createAndCommitIntermediateVirtualSnapshot) never get a directory.
		// unmountDirIfMounted and the rename below both treat that as a no-op.
		if err := s.unmountDirIfMounted(ctx, path); err != nil {
			return err
		}
		// Rename now (one fast, atomic syscall) and delete after the
		// transaction closes, so the slow recursive delete doesn't hold the
		// metadata store's write lock.
		renamed = filepath.Join(s.root, "snapshots", "rm-"+id)
		if err = os.Rename(path, renamed); err != nil {
			if !os.IsNotExist(err) {
				return fmt.Errorf("failed to rename: %w", err)
			}
			renamed = "" // path never existed; nothing to restore or clean up below
		}
		restore = true
		return nil
	})
	if err != nil {
		if renamed != "" && restore {
			if err1 := os.Rename(renamed, path); err1 != nil {
				// May cause inconsistent data on disk.
				log.G(ctx).WithError(err1).WithField("path", renamed).Error("failed to rename after failed remove")
			}
		}
		return err
	}
	if renamed != "" {
		if err := os.RemoveAll(renamed); err != nil {
			// Must be cleaned up; any "rm-*" left behind can be removed when no
			// transactions are active.
			log.G(ctx).WithError(err).WithField("path", renamed).Warn("failed to remove snapshot directory")
		}
	}
	// The pull's build, if one is still running, is closed before the hold is
	// released: a build finishing its image takes the hold as it completes,
	// and a release before that would find nothing and leave the hold that
	// lands after it with nothing to release it.
	s.closeStagedBuild(ctx, key, labels)
	// A record that took a hold carries both labels, written together. What
	// the release leaves unwanted is the next collection's to reclaim.
	if root := labels[rootDigestLabel]; root != "" {
		s.releaseHold(ctx, root, labels[holderLabel])
		// Counted before the store is marked, so a collection that reads the
		// count too early to cover this release leaves the mark for the next.
		s.releases.Add(1)
		s.dirty.Store(true)
	}
	return nil
}

// releaseHold drops one of the ocicfs store's holds on root, logging a failure
// rather than reporting it: every caller has already passed the point where it
// could undo its own work, so what a failure leaves behind is an image held
// longer than it need be.
func (s *snapshotter) releaseHold(ctx context.Context, root, holder string) {
	if err := s.engine.Release(ctx, root, holder); err != nil {
		log.G(ctx).WithError(err).WithFields(log.Fields{"digest": root, "holder": holder}).
			Warn("failed to release the image hold")
	}
}

// Walk invokes fn for each committed snapshot matching the given filters. The
// garbage collector uses it to enumerate what exists, so everything recorded
// in the metadata store — including bookkeeping snapshots — must surface here
// or it leaks.
func (s *snapshotter) Walk(ctx context.Context, fn snapshots.WalkFunc, filters ...string) error {
	log.G(ctx).WithField("filters", filters).Trace("cfs snapshotter: walk")
	return s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		return storage.WalkInfo(ctx, fn, filters...)
	})
}

// Close stops the store collector, abandons the image builds in progress and
// releases the snapshotter's metadata store and the containerd connection it
// reads image blobs over. It is safe to call on an already-closed
// snapshotter.
func (s *snapshotter) Close() error {
	log.L.Trace("cfs snapshotter: close")
	s.cancel()
	s.wg.Wait()
	closeBuilds(s.takeBuilds(func(buildKey, *openBuild) bool { return true }))
	closeBuilds(s.takeFinishing(""))
	err := s.blobs.Close()
	if s.ms != nil {
		err = errors.Join(err, s.ms.Close())
	}
	return err
}

// optFields renders the snapshot info fields the given opts set. An Opt
// mutates an Info, so applying the opts to a zero Info exposes exactly what
// the caller attached — in practice the labels, which carry the
// remote-snapshotter protocol (the containerd.io/snapshot.ref name and the
// containerd.io/snapshot/* chain labels) and are otherwise invisible until
// they land in the metadata store.
func optFields(opts []snapshots.Opt) log.Fields {
	var info snapshots.Info
	for _, opt := range opts {
		if err := opt(&info); err != nil {
			return log.Fields{"optserror": err.Error()}
		}
	}
	fields := log.Fields{}
	if info.Name != "" {
		fields["optname"] = info.Name
	}
	if info.Parent != "" {
		fields["optparent"] = info.Parent
	}
	if len(info.Labels) > 0 {
		fields["labels"] = info.Labels
	}
	return fields
}

// privateLabels picks this snapshotter's own labels out of a snapshot's label
// set, returning nil when there are none.
func privateLabels(labels map[string]string) map[string]string {
	var private map[string]string
	for k, v := range labels {
		if !strings.HasPrefix(k, privateLabelPrefix) {
			continue
		}
		if private == nil {
			private = make(map[string]string, len(labels))
		}
		private[k] = v
	}
	return private
}

// errStagePull reports that the unpack handshake arrived while pulls are
// staged. Prepare answers it with a staging snapshot instead of a virtual one,
// so the caller fetches and applies the layer itself.
var errStagePull = errors.New("stage the pull")

// createAndCommitIntermediateVirtualSnapshot answers the unpack handshake when
// the caller names a locally stored image containing the requested chain. The
// snapshot is recorded as pure metadata — created and committed under the
// requested name, with the caller's labels, the chain-member marker, and zero
// usage, in one transaction — and ErrAlreadyExists is reported so the caller
// skips fetching and applying the layer. Nothing mounts an intermediate
// snapshot, so no directory is provisioned, and a concurrent handshake that
// loses the commit race rolls back whole, leaving nothing to clean up.
//
// A caller naming no image at all is refused: it is outside the protocol the
// handshake belongs to. Where staging is allowed, every other handshake is
// answered with errStagePull before the store is even consulted — a pull is
// staged whether or not the store already holds its image, so the runtime's
// own content store keeps the layers of everything it pulled. Otherwise the
// store decides: an image it does not hold, or holds without the requested
// chain (the shape a moved tag takes while the caller unpacks the manifest
// the tag now points at), is declined. Every check runs before the
// transaction, so no answer leaves a record behind.
//
// Admitting the image's last chain also pins the image under this
// snapshotter. From then on containerd holds a durable record standing for
// content it will only mount later, and the hold is what stops an ocicfs remove
// from taking that content away in between — a pull followed by a remove
// followed by a run would otherwise fail at the run. The hold is taken before
// the record exists, because a record with no hold would leave content
// containerd counts on reclaimable, and dropped again if the record then fails
// to land.
func (s *snapshotter) createAndCommitIntermediateVirtualSnapshot(ctx context.Context, key, parent, name string, labels map[string]string, opts []snapshots.Opt) error {
	imageRef := labels[imageRefLabel]
	if imageRef == "" {
		return fmt.Errorf("layer chain %q was pulled without image-identity annotations; containerd forwards them only when its config sets enable_remote_snapshot_annotations = \"true\" under [proxy_plugins.cfs.exports]: %w", name, errdefs.ErrFailedPrecondition)
	}
	if s.admitAny {
		return errStagePull
	}
	info, err := s.engine.Inspect(ctx, imageRef)
	if errors.Is(err, ocicfs.ErrNotFound) {
		return fmt.Errorf("image %q is not present in the local store: %w", imageRef, errdefs.ErrFailedPrecondition)
	}
	if err != nil {
		return fmt.Errorf("inspect image %q for layer chain %q: %w", imageRef, name, err)
	}
	found := false
	for _, layer := range info.Layers {
		if layer.ChainID.String() == name {
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("layer chain %q does not belong to image %q: %w", name, imageRef, errdefs.ErrFailedPrecondition)
	}

	private := map[string]string{chainMemberLabel: "true"}
	if n := len(info.Layers); info.Layers[n-1].ChainID.String() == name {
		holder := RecordHolder(name)
		if err := s.engine.Hold(ctx, info.Root.String(), holder); err != nil {
			return fmt.Errorf("hold image %q: %w", imageRef, err)
		}
		private[rootDigestLabel] = info.Root.String()
		private[holderLabel] = holder
	}

	err = s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		if _, err := storage.CreateSnapshot(ctx, snapshots.KindActive, key, parent, opts...); err != nil {
			return fmt.Errorf("create intermediate snapshot %q: %w", name, err)
		}
		chainLabels := []snapshots.Opt{
			snapshots.WithLabels(labels),
			snapshots.WithLabels(private),
		}
		if _, err := storage.CommitActive(ctx, key, name, snapshots.Usage{}, append(opts, chainLabels...)...); err != nil {
			return fmt.Errorf("commit intermediate snapshot %q: %w", name, err)
		}
		return nil
	})
	if holder := private[holderLabel]; err != nil && holder != "" {
		// No record was written for this hold. It stays only when a record
		// of this name owns it: the holder is named after the record, so
		// that record's own hold on the same image is the one this call
		// took again, whether the record was there before or a concurrent
		// admission wrote it while this one failed. Any other record, such
		// as one admitted earlier as a lower part of a larger image, owns
		// nothing, and removing it would never release the hold.
		if !s.recordOwnsHold(ctx, name, info.Root.String(), holder) {
			s.releaseHold(ctx, info.Root.String(), holder)
		}
	}
	if err != nil && !errdefs.IsAlreadyExists(err) {
		return err
	}
	log.G(ctx).WithFields(log.Fields{
		"key":    key,
		"name":   name,
		"parent": parent,
	}).Info("committed intermediate virtual snapshot")
	return fmt.Errorf("intermediate virtual snapshot %q: %w", name, errdefs.ErrAlreadyExists)
}

// recordOwnsHold reports whether the committed record name carries holder's
// hold on root; a record that does not exist owns nothing. A record that
// cannot be read is taken to own it: keeping a hold too many costs space
// until the next start, dropping one too few leaves content the runtime
// counts on removable.
func (s *snapshotter) recordOwnsHold(ctx context.Context, name, root, holder string) bool {
	var labels map[string]string
	err := s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		_, info, _, err := storage.GetInfo(ctx, name)
		labels = info.Labels
		return err
	})
	if errdefs.IsNotFound(err) {
		return false
	}
	if err != nil {
		log.G(ctx).WithError(err).WithField("name", name).Warn("failed to read the record an image hold belongs to")
		return true
	}
	return labels[holderLabel] == holder && labels[rootDigestLabel] == root
}

// commitRecord commits key as name and records its directory usage;
// staging records use no disk space. private supplies replacement private
// labels, or nil preserves them. snapshot.ref is always carried over: an
// unpacker may omit it when Prepare added it on the unpacker's behalf.
func (s *snapshotter) commitRecord(ctx context.Context, name, key string, private map[string]string, opts []snapshots.Opt) error {
	return s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		id, info, _, err := storage.GetInfo(ctx, key)
		if err != nil {
			return err
		}
		var usage snapshots.Usage
		if info.Labels[stagingLabel] == "" {
			du, err := fs.DiskUsage(ctx, s.getSnapshotDir(id))
			if err != nil {
				return err
			}
			usage = snapshots.Usage(du)
		}
		own := private
		if own == nil {
			own = privateLabels(info.Labels)
		}
		if chainID := info.Labels[intermediateSnapshotLabel]; chainID != "" {
			own = maps.Clone(own)
			if own == nil {
				own = map[string]string{}
			}
			own[intermediateSnapshotLabel] = chainID
		}
		if len(own) > 0 {
			opts = append(opts, snapshots.WithLabels(own))
		}
		if _, err := storage.CommitActive(ctx, key, name, usage, opts...); err != nil {
			return fmt.Errorf("failed to commit snapshot: %w", err)
		}
		return nil
	})
}

// createStagingSnapshot records the active snapshot of a staged layer and
// returns its placeholder mount. The record is all there is to it: the layer
// goes into the ocicfs store through the differ, so no directory is
// provisioned and no ancestor is consulted.
func (s *snapshotter) createStagingSnapshot(ctx context.Context, key, parent string, opts []snapshots.Opt) ([]mount.Mount, error) {
	err := s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		if _, err := storage.CreateSnapshot(ctx, snapshots.KindActive, key, parent, opts...); err != nil {
			return fmt.Errorf("failed to create staging snapshot: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	log.G(ctx).WithFields(log.Fields{"key": key, "parent": parent}).Debug("cfs snapshotter created staging snapshot")
	return stagingMount(key), nil
}

// createSnapshot records an active or view snapshot in the metadata store
// and provisions its overlay directories within the same transaction: a
// failed provisioning rolls the record back, and a failed transaction commit
// leaves no directory behind. The record — key, parent chain, kind, labels —
// is what a snapshot durably is; the directories and the mounts over them
// are the data plane.
func (s *snapshotter) createSnapshot(ctx context.Context, kind snapshots.Kind, key, parent string, opts []snapshots.Opt) ([]mount.Mount, error) {
	var (
		sn   storage.Snapshot
		path string
	)
	err := s.ms.WithTransaction(ctx, true, func(ctx context.Context) error {
		var terr error
		if sn, terr = storage.CreateSnapshot(ctx, kind, key, parent, opts...); terr != nil {
			return fmt.Errorf("failed to create snapshot: %w", terr)
		}
		path = s.getSnapshotDir(sn.ID)
		if err := provisionOverlayDirs(path, kind); err != nil {
			return err
		}
		return s.labelUpper(path, kind)
	})
	if err != nil {
		// The rollback discards the record; the directory, if it was
		// created before the transaction failed to commit, is ours to drop.
		if path != "" {
			if rerr := os.RemoveAll(path); rerr != nil {
				log.G(ctx).WithError(rerr).WithField("path", path).Warn("failed to remove snapshot directory after failed create")
			}
		}
		return nil, err
	}

	log.G(ctx).WithFields(log.Fields{
		"key":    key,
		"parent": parent,
		"kind":   kind,
	}).Debug("cfs snapshotter created snapshot")

	mounts, err := s.mounts(ctx, key)
	if err != nil {
		if removeErr := s.Remove(ctx, key); removeErr != nil && !errdefs.IsNotFound(removeErr) {
			log.G(ctx).WithError(removeErr).WithField("key", key).Warn("failed to roll back snapshot after mount failure")
		}
		return nil, err
	}
	return mounts, nil
}

// provisionOverlayDirs creates a snapshot directory and, for an active
// snapshot, the upper and work directories its overlay mount names inside it.
// The upper is where the snapshot's own writes land — docker's init files, a
// running container's changes — and where a committed snapshot's content lives
// when a descendant stacks it as a lower.
func provisionOverlayDirs(dir string, kind snapshots.Kind) error {
	if err := os.Mkdir(dir, 0700); err != nil {
		return fmt.Errorf("failed to create snapshot dir: %w", err)
	}
	if kind != snapshots.KindActive {
		return nil
	}
	for _, name := range []string{"upper", "work"} {
		if err := os.Mkdir(filepath.Join(dir, name), 0755); err != nil { //nolint:gosec // G301: the merged root inherits the upper's mode and must be world-traversable
			return fmt.Errorf("failed to create %s dir: %w", name, err)
		}
	}
	return nil
}

// labelUpper gives the upper directory of an active snapshot in dir the
// SELinux label for writable container content, s.upperLabel.
//
// The upper directory is the root of the snapshot's overlay, and engines such
// as Docker with the containerd image store give that overlay no label of its
// own. Without this, the root, and every file a container creates directly in
// it, would carry the label of the snapshotter's root, which confined
// containers are not allowed to execute or, depending on the policy, write.
// Files in the image's directories already get the label of the image's
// metadata, which ocicfs mounts with the same label.
//
// A filesystem without per-file SELinux labels, such as one mounted with
// context=, refuses the label with EOPNOTSUPP: its mount option labels the
// upper directory instead, so that refusal is not an error. Any other refusal,
// such as a type the loaded policy lacks or a domain that may not relabel, is
// a misconfiguration: it fails the snapshot with an error that names the
// label, rather than give confined containers a root they can only partly use.
func (s *snapshotter) labelUpper(dir string, kind snapshots.Kind) error {
	if s.upperLabel == "" || kind != snapshots.KindActive {
		return nil
	}
	err := s.setFileLabel(filepath.Join(dir, "upper"), s.upperLabel)
	if err == nil || errors.Is(err, unix.EOPNOTSUPP) {
		return nil
	}
	return fmt.Errorf("failed to set SELinux label %s: %w", s.upperLabel, err)
}

// getSnapshotDir returns the directory backing the snapshot with the given id.
func (s *snapshotter) getSnapshotDir(id string) string {
	return filepath.Join(s.root, "snapshots", id)
}

// mounts returns the mounts exposing the filesystem of the snapshot identified
// by key: one flat overlay over the lowers composed from its parent chain and,
// for an active snapshot, its upper and work directories. A staging snapshot
// has nothing to mount and gets its placeholder instead. No write transaction
// may be opened while mountMu is held: Remove holds a write transaction while
// waiting for that mutex, and bbolt serializes writers.
func (s *snapshotter) mounts(ctx context.Context, key string) ([]mount.Mount, error) {
	// Resolve the snapshot and its full ancestor list, nearest parent first,
	// in one read transaction for a consistent view of the chain. The list
	// mixes real deltas and image chain snapshots, and each ancestor's labels
	// come along because they are what tells the two apart.
	var (
		id        string
		kind      snapshots.Kind
		staging   bool
		ancestors []ancestor
	)
	err := s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		var (
			info snapshots.Info
			terr error
		)
		if id, info, _, terr = storage.GetInfo(ctx, key); terr != nil {
			return fmt.Errorf("failed to get snapshot info: %w", terr)
		}
		if info.Kind != snapshots.KindActive && info.Kind != snapshots.KindView {
			return fmt.Errorf("requested snapshot %s has kind %s, want active or view: %w", key, info.Kind, errdefs.ErrFailedPrecondition)
		}
		kind = info.Kind
		if staging = info.Labels[stagingLabel] != ""; staging {
			return nil
		}
		for name := info.Parent; name != ""; {
			aid, ainfo, _, err := storage.GetInfo(ctx, name)
			if err != nil {
				return fmt.Errorf("resolve parent snapshot %s: %w", name, err)
			}
			ancestors = append(ancestors, ancestor{id: aid, name: name, labels: ainfo.Labels})
			name = ainfo.Parent
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if staging {
		return stagingMount(key), nil
	}
	lowers, foundChain, err := s.composeLowers(ctx, ancestors)
	if err != nil {
		return nil, err
	}
	dir := s.getSnapshotDir(id)
	if !foundChain {
		return nil, fmt.Errorf("snapshot has no image in its ancestry; scratch snapshots are not supported (a pull failing here means containerd sent no unpack handshake: containerd 2.1+ with the cfs unpack_config entry is required): %w", errdefs.ErrInvalidArgument)
	}
	opts := []string{
		"lowerdir=" + strings.Join(lowers, ":") + "::" + s.objectsDir,
		"redirect_dir=on",
		"metacopy=on",
	}
	if s.verityRequired {
		opts = append(opts, "verity=require")
	}
	if kind == snapshots.KindActive {
		opts = append([]string{
			"workdir=" + filepath.Join(dir, "work"),
			"upperdir=" + filepath.Join(dir, "upper"),
		}, opts...)
	}
	return []mount.Mount{{Source: "overlay", Type: "overlay", Options: opts}}, nil
}

// ancestor is one entry of a snapshot's parent chain as the mount walk needs
// it: where its directories live, what it is called, and the labels that
// classify it.
type ancestor struct {
	id     string
	name   string
	labels map[string]string
}

// composeLowers walks a snapshot's ancestors, nearest parent first, collecting
// the lower directories its mount stacks, and reports whether the walk reached
// an image.
//
// A real delta contributes its upper directory (provisionOverlayDirs made it)
// and the walk continues. An image chain member ends it: its EROFS metadata
// mount is the last lower, and that mount is the whole image already
// flattened, so older, shorter chain snapshots above it add nothing (and have
// no directory to mount anyway). Stopping is also required for correctness:
// the image has no whiteout markers, so anything stacked below it would leak
// through wherever a layer deleted a file, and shared layer prefixes mean a
// longer image's chain sits above a shorter one's.
//
// The chain member is mounted by the chainID its snapshot.ref label records,
// never by its own name: a chain snapshot committed by the caller is named for
// the caller's own bookkeeping, and only the label names the image content.
//
// A committed staged record that is no chain member is the chain of an image
// the runtime never had the snapshotter build — its chain already existed as
// a prefix of a longer image's when the runtime unpacked it, so the unpacker
// skipped every layer. The walk reaching it means a container wants exactly
// that image, so the record is promoted into a chain member first (see
// promoteStagedRecord) and then ends the walk like any other.
//
// A chain member whose image the ocicfs store no longer has is rebuilt from
// the runtime's content first (see restoreImage). A rebuild that cannot be
// done is logged and the walk goes on: the image's metadata may still be
// mounted, and a mount that is not fails with its own error.
func (s *snapshotter) composeLowers(ctx context.Context, ancestors []ancestor) ([]string, bool, error) {
	lowers := make([]string, 0, len(ancestors))
	for _, a := range ancestors {
		dir := s.getSnapshotDir(a.id)
		var chainID string
		switch {
		case isChainMember(a.labels, dir):
			chainID = a.labels[intermediateSnapshotLabel]
			if chainID == "" {
				return nil, false, fmt.Errorf("image snapshot %s names no layer chain in its %s label: %w", a.name, intermediateSnapshotLabel, errdefs.ErrFailedPrecondition)
			}
			if err := s.restoreImage(ctx, chainID, a.labels[rootDigestLabel], a.labels[holderLabel]); err != nil {
				log.G(ctx).WithError(err).WithFields(log.Fields{"chain": chainID, "root": a.labels[rootDigestLabel]}).
					Warn("cfs snapshotter: image is missing from the ocicfs store and cannot be restored from containerd's content")
			}
		case a.labels[stagingLabel] != "":
			var err error
			if chainID, err = s.promoteStagedRecord(ctx, a.name); err != nil {
				return nil, false, err
			}
		default:
			lowers = append(lowers, filepath.Join(dir, "upper"))
			continue
		}
		fsDir := filepath.Join(dir, "fs")
		if err := s.ensureChainMounted(ctx, chainID, fsDir); err != nil {
			return nil, false, err
		}
		return append(lowers, fsDir), true, nil
	}
	return lowers, false, nil
}

// promoteStagedRecord makes a staged chain usable as a container's image.
// It adopts a stored image ending at the chain or, in admit-any mode, builds
// one from complete content in containerd's content store. A stored prefix
// alone is not enough.
//
// Promotions are serialized and recheck the record to avoid duplicate work.
// Only promotion labels are updated, preserving concurrent label changes.
// Failure leaves the record retryable and releases any newly taken hold.
func (s *snapshotter) promoteStagedRecord(ctx context.Context, name string) (string, error) {
	s.promoteMu.Lock()
	defer s.promoteMu.Unlock()

	var labels map[string]string
	err := s.ms.WithTransaction(ctx, false, func(ctx context.Context) error {
		_, info, _, err := storage.GetInfo(ctx, name)
		labels = info.Labels
		return err
	})
	if err != nil {
		return "", fmt.Errorf("resolve recorded chain snapshot %s: %w", name, err)
	}
	chainID := labels[intermediateSnapshotLabel]
	if chainID == "" {
		return "", fmt.Errorf("image snapshot %s names no layer chain in its %s label: %w", name, intermediateSnapshotLabel, errdefs.ErrFailedPrecondition)
	}
	if labels[chainMemberLabel] != "" {
		return chainID, nil
	}
	ns, err := namespaces.NamespaceRequired(ctx)
	if err != nil {
		return "", fmt.Errorf("promote recorded chain %s: %w", chainID, err)
	}
	start := time.Now()
	holder := RecordHolder(name)
	candidates, _, err := s.storedChain(ctx, chainID)
	if err != nil {
		return "", fmt.Errorf("look up recorded chain %s in the ocicfs store: %w", chainID, err)
	}
	stored, info, err := s.holdStored(ctx, candidates, chainID, holder)
	if err != nil {
		return "", err
	}
	if info != nil {
		// An image the store holds by digest alone is named by its digest:
		// an empty value would remove the label.
		ref := cmp.Or(stored.Ref, info.Root.String())
		if err := s.publishPromotion(ctx, name, chainID, info.Root, holder, ref); err != nil {
			return "", err
		}
		log.G(ctx).WithFields(log.Fields{
			"name":      name,
			"namespace": ns,
			"chain":     chainID,
			"image":     ref,
			"root":      info.Root,
			"source":    "store",
			"elapsed":   time.Since(start).Seconds(),
		}).Info("cfs snapshotter: promoted recorded chain")
		return chainID, nil
	}
	if !s.admitAny {
		return "", fmt.Errorf("image unavailable for layer chain %s: this snapshotter requires it in the ocicfs store (-admit=preloaded); use ocicfs pull <image>: %w", chainID, errdefs.ErrFailedPrecondition)
	}
	manifests, err := s.loadedManifests(ctx)
	if err != nil {
		return "", fmt.Errorf("find an image for recorded chain %s: %w", chainID, err)
	}
	m, ok, err := s.buildableManifest(ctx, manifests, chainID)
	if err != nil {
		return "", fmt.Errorf("find an image for recorded chain %s: %w", chainID, err)
	}
	if !ok {
		return "", fmt.Errorf("image unavailable for layer chain %s: missing from ocicfs and no complete local image for this host; use ocicfs pull <image> or docker load -i <archive>: %w", chainID, errdefs.ErrFailedPrecondition)
	}

	ref, err := s.buildLoadedImage(ctx, m, holder)
	if err != nil {
		return "", fmt.Errorf("promote recorded chain %s: %w", chainID, err)
	}
	if err := s.publishPromotion(ctx, name, chainID, m.root, holder, ref); err != nil {
		return "", err
	}
	log.G(ctx).WithFields(log.Fields{
		"name":      name,
		"namespace": ns,
		"chain":     chainID,
		"image":     ref,
		"root":      m.root,
		"source":    "content",
		"elapsed":   time.Since(start).Seconds(),
	}).Info("cfs snapshotter: promoted recorded chain")
	return chainID, nil
}

// publishPromotion records the held image on the snapshot and clears its
// staging marker. If publication fails, it releases the unowned hold even
// after cancellation and schedules collection.
func (s *snapshotter) publishPromotion(ctx context.Context, name, chainID string, root digest.Digest, holder, ref string) error {
	err := s.setLabels(ctx, name, map[string]string{
		chainMemberLabel:    "true",
		rootDigestLabel:     root.String(),
		holderLabel:         holder,
		imageRefLabel:       ref,
		manifestDigestLabel: root.String(),
		stagingLabel:        "",
	})
	if err != nil {
		s.releaseHold(context.WithoutCancel(ctx), root.String(), holder)
		s.collectSoon()
		return fmt.Errorf("publish recorded chain %s as a chain member: %w", chainID, err)
	}
	return nil
}

// restoreImage rebuilds the image a chain member holds when the ocicfs store
// no longer has it: its manifest, its config or its composefs binding is
// gone, which is how a repair of the store leaves an image it found damaged.
// Only admit-any mode rebuilds, and only for a record that holds its image
// as root under holder. The image is built from the manifest with that root
// among those the runtime's image records name, provided the content store
// holds every layer, and under the name the runtime knows it by; the hold
// the record already owns is taken again by the build and never released
// here. Rebuilds are serialized and recheck the store, so concurrent
// container starts build once. An intact image, or one whose state cannot be
// read, is left alone. An error names the image and how to restore it by
// hand: by the runtime's name once its manifest is found, by root until then.
func (s *snapshotter) restoreImage(ctx context.Context, chainID, root, holder string) (err error) {
	if !s.admitAny || root == "" || holder == "" {
		return nil
	}
	if _, err := s.engine.Inspect(ctx, root); !errors.Is(err, ocicfs.ErrNotFound) {
		return nil
	}
	s.promoteMu.Lock()
	defer s.promoteMu.Unlock()
	if _, err := s.engine.Inspect(ctx, root); !errors.Is(err, ocicfs.ErrNotFound) {
		return nil
	}
	image := root
	defer func() {
		if err != nil {
			err = fmt.Errorf("%w; use ocicfs pull %s, or docker image rm and docker pull", err, image)
		}
	}()
	start := time.Now()
	manifests, err := s.loadedManifests(ctx)
	if err != nil {
		return fmt.Errorf("find image %s in containerd: %w", root, err)
	}
	// One manifest only: images with the same layers and different configs
	// share a chain, and the record holds exactly this one.
	i := slices.IndexFunc(manifests, func(m loadedManifest) bool { return m.root.String() == root })
	if i < 0 {
		return fmt.Errorf("containerd has no image with manifest %s for this host: %w", root, errdefs.ErrNotFound)
	}
	ref := loadedImageRef(manifests[i])
	image = ref
	m, ok, err := s.buildableManifest(ctx, manifests[i:i+1], chainID)
	if err != nil {
		return fmt.Errorf("find the layers of image %q in containerd: %w", ref, err)
	}
	if !ok {
		return fmt.Errorf("containerd's content store does not hold every layer of image %q: %w", ref, errdefs.ErrNotFound)
	}
	build, err := s.engine.NewBuild(ctx, ref,
		ocicfs.WithBlobSource(s.blobs), ocicfs.WithResolvedRoot(m.root), ocicfs.WithHold(holder))
	if err != nil {
		return fmt.Errorf("begin building image %q: %w", ref, err)
	}
	if _, err := build.Finish(ctx); err != nil {
		return fmt.Errorf("build image %q: %w", ref, err)
	}
	log.G(ctx).WithFields(log.Fields{
		"chain":   chainID,
		"image":   ref,
		"root":    root,
		"elapsed": time.Since(start).Seconds(),
	}).Info("cfs snapshotter: restored image from containerd's content")
	// Collections fail while a held image has no binding.
	s.collectSoon()
	return nil
}

// isChainMember reports whether an ancestor snapshot stands for an image layer
// chain, given its labels and the directory backing it. The chain-member label
// decides it, so a leftover directory cannot mislead the walk, and a staging
// record — metadata only, like a chain member, but standing for a layer whose
// image is not finished — never is one. A record committed before those
// labels existed has none to read and falls back to how it looks on disk: an
// image chain snapshot is metadata only, while every delta owns the upper and
// work directories its content lives in.
func isChainMember(labels map[string]string, dir string) bool {
	if labels[chainMemberLabel] != "" {
		return true
	}
	if labels[stagingLabel] != "" {
		return false
	}
	return !pathExists(filepath.Join(dir, "upper")) && !pathExists(filepath.Join(dir, "work"))
}

// ensureChainMounted mounts an image's read-only EROFS metadata at fsDir if the
// shared mount is not already present. The ocicfs store resolves the layer
// chain to a stored image and mounts it in one call.
func (s *snapshotter) ensureChainMounted(ctx context.Context, chainID, fsDir string) error {
	s.mountMu.Lock()
	defer s.mountMu.Unlock()

	mounted, err := s.isMounted(fsDir)
	if err != nil {
		return err
	}
	if mounted {
		return nil
	}
	if err := os.MkdirAll(fsDir, 0755); err != nil { //nolint:gosec // G301: rootfs mount target must be world-traversable
		return fmt.Errorf("create chain mount dir %s: %w", fsDir, err)
	}
	if err := s.engine.MountChain(ctx, chainID, fsDir, ocicfs.WithMetadataOnly()); err != nil {
		if errors.Is(err, ocicfs.ErrNotFound) {
			return fmt.Errorf("image not found in the ocicfs store; pull it with ocicfs before running the container (chain %s): %w", chainID, errdefs.ErrFailedPrecondition)
		}
		return fmt.Errorf("mount image chain %s at %s: %w", chainID, fsDir, err)
	}
	return nil
}

// unmountDirIfMounted tears down a shared image metadata mount in dir.
// Snapshots with no such mount are left untouched.
func (s *snapshotter) unmountDirIfMounted(ctx context.Context, dir string) error {
	s.mountMu.Lock()
	defer s.mountMu.Unlock()

	fsDir := filepath.Join(dir, "fs")
	mounted, err := s.isMounted(fsDir)
	if err != nil {
		return err
	}
	if !mounted {
		return nil
	}
	if err := s.engine.Unmount(ctx, fsDir); err != nil {
		return fmt.Errorf("unmount %s: %w", fsDir, err)
	}
	return nil
}

// pathExists reports whether the path itself exists, without following a
// final symlink.
func pathExists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

// isMounted reports whether path is a mount point, treating a missing path as
// not mounted.
func (s *snapshotter) isMounted(path string) (bool, error) {
	mounted, err := s.mounted(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("check mount %s: %w", path, err)
	}
	return mounted, nil
}
