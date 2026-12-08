// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/containerd/containerd/v2/core/content"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	"github.com/containerd/containerd/v2/core/metadata"
	"github.com/containerd/containerd/v2/core/mount"
	"github.com/containerd/containerd/v2/core/snapshots"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/snapshotters"
	"github.com/containerd/containerd/v2/plugins/content/local"
	"github.com/containerd/errdefs"
	"github.com/foundriesio/ocicfs/pkg/ocicfs"
	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/identity"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	bolt "go.etcd.io/bbolt"

	"github.com/foundriesio/cfs-snapshotter/internal/snapshot"
)

// fakeStore stands in for the ocicfs store: the images it holds, by the
// names a caller may use for them, and the holds on them.
type fakeStore struct {
	mu     sync.Mutex
	images map[string]fakeImage
	holds  map[digest.Digest][]string
	// owned is the image each chain record holds, by chain.
	owned map[string]digest.Digest
	// afterMetadata, when set, runs once after the next Metadata call.
	afterMetadata func()
}

type fakeImage struct {
	md   *ocicfs.ImageMetadata
	info *ocicfs.ImageInfo
}

func (s *fakeStore) lookup(ref string) (fakeImage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// A digest-pinned reference names the image by that digest alone.
	if _, pinned, ok := strings.Cut(ref, "@"); ok {
		ref = pinned
	}
	img, ok := s.images[ref]
	if !ok {
		return fakeImage{}, fmt.Errorf("%s: %w", ref, ocicfs.ErrNotFound)
	}
	return img, nil
}

func (s *fakeStore) Metadata(_ context.Context, ref string) (*ocicfs.ImageMetadata, error) {
	img, err := s.lookup(ref)
	if s.afterMetadata != nil {
		s.afterMetadata()
		s.afterMetadata = nil
	}
	return img.md, err
}

func (s *fakeStore) Inspect(_ context.Context, ref string) (*ocicfs.ImageInfo, error) {
	img, err := s.lookup(ref)
	return img.info, err
}

func (s *fakeStore) Holds(context.Context) (map[digest.Digest][]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.holds, nil
}

// admit answers a handshake the way the snapshotter does in preloaded mode:
// the named image must be stored and contain the chain, and admitting the
// image's last chain holds the image under the chain record's holder. A
// chain that is recorded already keeps whatever its record holds. It
// returns the root of the image the new record holds, if it holds one.
func (s *fakeStore) admit(name, chain string, recorded bool) (digest.Digest, error) {
	img, err := s.lookup(name)
	if err != nil {
		return "", fmt.Errorf("image %q is not present in the local store: %w", name, errdefs.ErrFailedPrecondition)
	}
	layers := img.info.Layers
	i := slices.IndexFunc(layers, func(l ocicfs.LayerInfo) bool { return l.ChainID.String() == chain })
	if i < 0 {
		return "", fmt.Errorf("layer chain %q does not belong to image %q: %w", chain, name, errdefs.ErrFailedPrecondition)
	}
	if i == len(layers)-1 && !recorded {
		s.mu.Lock()
		s.holds[img.info.Root] = append(s.holds[img.info.Root], snapshot.RecordHolder(chain))
		s.owned[chain] = img.info.Root
		s.mu.Unlock()
		return img.info.Root, nil
	}
	return "", nil
}

// release drops the hold the record of chain took on its image, as
// removing that snapshot does.
func (s *fakeStore) release(chain string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	root, ok := s.owned[chain]
	if !ok {
		return
	}
	delete(s.owned, chain)
	holder := snapshot.RecordHolder(chain)
	s.holds[root] = slices.DeleteFunc(s.holds[root], func(h string) bool { return h == holder })
	if len(s.holds[root]) == 0 {
		delete(s.holds, root)
	}
}

// add stores an image under name with the given layers. note makes the
// config, and so the manifest, differ between images with the same layers.
// An index lists another platform's manifest ahead of the image's own.
func (s *fakeStore) add(name string, layers []string, withIndex bool, note string) fakeImage {
	diffIDs := make([]digest.Digest, len(layers))
	for i, l := range layers {
		diffIDs[i] = digest.FromString(l)
	}
	chains := identity.ChainIDs(slices.Clone(diffIDs))
	blob := func(mediaType, body string) ocicfs.MetadataBlob {
		return ocicfs.MetadataBlob{
			Descriptor: ocispec.Descriptor{MediaType: mediaType, Digest: digest.FromString(body), Size: int64(len(body))},
			Bytes:      []byte(body),
		}
	}
	config := blob(ocispec.MediaTypeImageConfig, fmt.Sprintf(`{"note":%q,"layers":%q}`, note, layers))
	manifest := blob(ocispec.MediaTypeImageManifest, fmt.Sprintf(`{"config":%q}`, config.Descriptor.Digest))
	md := &ocicfs.ImageMetadata{Manifest: manifest, Config: config}
	if withIndex {
		body, err := json.Marshal(ocispec.Index{
			MediaType: ocispec.MediaTypeImageIndex,
			Manifests: []ocispec.Descriptor{otherPlatformManifest, manifest.Descriptor},
		})
		if err != nil {
			panic(err)
		}
		index := blob(ocispec.MediaTypeImageIndex, string(body))
		md.Index = &index
	}
	info := &ocicfs.ImageInfo{Root: manifest.Descriptor.Digest, DiffIDs: diffIDs}
	for i := range diffIDs {
		info.Layers = append(info.Layers, ocicfs.LayerInfo{DiffID: diffIDs[i], ChainID: chains[i]})
	}
	img := fakeImage{md: md, info: info}
	s.mu.Lock()
	s.images[name] = img
	s.images[info.Root.String()] = img
	s.mu.Unlock()
	return img
}

// otherPlatformManifest is the entry an index image's index lists first.
// Registration never stores the blob, otherPlatformBody.
const otherPlatformBody = "another platform's manifest"

var otherPlatformManifest = ocispec.Descriptor{
	MediaType: ocispec.MediaTypeImageManifest,
	Digest:    digest.FromString(otherPlatformBody),
	Size:      int64(len(otherPlatformBody)),
}

// The labels the snapshotter writes on a record that holds an image.
const (
	rootDigestLabel = "io.foundries.cfs/root-digest"
	holderLabel     = "io.foundries.cfs/holder"
)

// fakeBackend is the snapshotter behind the runtime's metadata layer. With
// admit set it answers a handshake as the snapshotter does in preloaded
// mode; without, it prepares an ordinary active snapshot for every request.
type fakeBackend struct {
	mu    sync.Mutex
	snaps map[string]snapshots.Info
	admit func(name, chain string, recorded bool) (digest.Digest, error)
	// release is told the name of each committed snapshot that is removed.
	release func(chain string)
}

func (b *fakeBackend) Prepare(_ context.Context, key, parent string, opts ...snapshots.Opt) ([]mount.Mount, error) {
	info := snapshots.Info{Name: key, Parent: parent, Kind: snapshots.KindActive}
	for _, opt := range opts {
		if err := opt(&info); err != nil {
			return nil, err
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if target := info.Labels[snapshots.LabelSnapshotRef]; target != "" && b.admit != nil {
		_, recorded := b.snaps[target]
		root, err := b.admit(info.Labels[snapshotters.TargetRefLabel], target, recorded)
		if err != nil {
			return nil, err
		}
		if !recorded {
			info.Name, info.Kind = target, snapshots.KindCommitted
			if root != "" {
				info.Labels[rootDigestLabel] = root.String()
				info.Labels[holderLabel] = snapshot.RecordHolder(target)
			}
			b.snaps[target] = info
		}
		return nil, fmt.Errorf("chain %s: %w", target, errdefs.ErrAlreadyExists)
	}
	b.snaps[key] = info
	return []mount.Mount{{Type: "bind", Source: "/nonexistent"}}, nil
}

func (b *fakeBackend) Stat(_ context.Context, key string) (snapshots.Info, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, ok := b.snaps[key]
	if !ok {
		return snapshots.Info{}, fmt.Errorf("snapshot %s: %w", key, errdefs.ErrNotFound)
	}
	return info, nil
}

func (b *fakeBackend) Walk(ctx context.Context, fn snapshots.WalkFunc, _ ...string) error {
	b.mu.Lock()
	infos := make([]snapshots.Info, 0, len(b.snaps))
	for _, info := range b.snaps {
		infos = append(infos, info)
	}
	b.mu.Unlock()
	for _, info := range infos {
		if err := fn(ctx, info); err != nil {
			return err
		}
	}
	return nil
}

func (b *fakeBackend) Remove(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	info, ok := b.snaps[key]
	if !ok {
		return fmt.Errorf("snapshot %s: %w", key, errdefs.ErrNotFound)
	}
	delete(b.snaps, key)
	if info.Kind == snapshots.KindCommitted && b.release != nil {
		b.release(key)
	}
	return nil
}

func (b *fakeBackend) active() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	var keys []string
	for key, info := range b.snaps {
		if info.Kind == snapshots.KindActive {
			keys = append(keys, key)
		}
	}
	return keys
}

func (b *fakeBackend) Update(_ context.Context, info snapshots.Info, _ ...string) (snapshots.Info, error) {
	return info, nil
}

func (b *fakeBackend) Usage(context.Context, string) (snapshots.Usage, error) {
	return snapshots.Usage{}, nil
}

func (b *fakeBackend) Mounts(context.Context, string) ([]mount.Mount, error) {
	return nil, errdefs.ErrNotImplemented
}

func (b *fakeBackend) View(context.Context, string, string, ...snapshots.Opt) ([]mount.Mount, error) {
	return nil, errdefs.ErrNotImplemented
}

func (b *fakeBackend) Commit(context.Context, string, string, ...snapshots.Opt) error {
	return errdefs.ErrNotImplemented
}

func (b *fakeBackend) Close() error { return nil }

// testRuntime is a runtime metadata store over a real content store and
// fakeBackend, so registration meets the runtime's own label, lease and
// garbage-collection behavior.
type testRuntime struct {
	runtimeStores
	ctx     context.Context
	db      *metadata.DB
	store   *fakeStore
	backend *fakeBackend
	images  images.Store
}

func newTestRuntime(t *testing.T, preloaded bool) *testRuntime {
	t.Helper()
	dir := t.TempDir()
	bdb, err := bolt.Open(filepath.Join(dir, "meta.db"), 0o600, nil)
	if err != nil {
		t.Fatalf("open metadata database: %v", err)
	}
	t.Cleanup(func() {
		if err := bdb.Close(); err != nil {
			t.Errorf("close metadata database: %v", err)
		}
	})
	cs, err := local.NewStore(filepath.Join(dir, "content"))
	if err != nil {
		t.Fatalf("create content store: %v", err)
	}
	store := &fakeStore{images: map[string]fakeImage{}, holds: map[digest.Digest][]string{}, owned: map[string]digest.Digest{}}
	backend := &fakeBackend{snaps: map[string]snapshots.Info{}, release: store.release}
	if preloaded {
		backend.admit = store.admit
	}
	db := metadata.NewDB(bdb, cs, map[string]snapshots.Snapshotter{registerSnapshotter: backend})
	ctx := namespaces.WithNamespace(context.Background(), "moby")
	if err := db.Init(ctx); err != nil {
		t.Fatalf("init metadata database: %v", err)
	}
	is := metadata.NewImageStore(db)
	return &testRuntime{
		runtimeStores: runtimeStores{
			content:   db.ContentStore(),
			images:    is,
			snapshots: db.Snapshotter(registerSnapshotter),
			leases:    metadata.NewLeaseManager(db),
		},
		ctx: ctx, db: db, store: store, backend: backend, images: is,
	}
}

func (r *testRuntime) register(ref string) error {
	_, err := registerUnderLease(r.ctx, r.store, r.runtimeStores, ref)
	return err
}

// collect runs the runtime's garbage collection and fails the test if a
// registration left a lease behind.
func (r *testRuntime) collect(t *testing.T) {
	t.Helper()
	held, err := r.leases.List(r.ctx)
	if err != nil {
		t.Fatalf("list leases: %v", err)
	}
	if len(held) != 0 {
		t.Fatalf("leases left behind: %v", held)
	}
	if _, err := r.db.GarbageCollect(r.ctx); err != nil {
		t.Fatalf("garbage collect: %v", err)
	}
}

func (r *testRuntime) hasBlob(d digest.Digest) bool {
	_, err := r.content.Info(r.ctx, d)
	return err == nil
}

func (r *testRuntime) hasSnapshot(chain digest.Digest) bool {
	_, err := r.snapshots.Stat(r.ctx, chain.String())
	return err == nil
}

// wantRegistered checks that img is recorded under name with the given
// target and that its blobs and every layer chain are present.
func (r *testRuntime) wantRegistered(t *testing.T, name string, img fakeImage, target digest.Digest) {
	t.Helper()
	rec, err := r.images.Get(r.ctx, name)
	if err != nil {
		t.Fatalf("image record %s: %v", name, err)
	}
	if rec.Target.Digest != target {
		t.Errorf("image %s targets %s, want %s", name, rec.Target.Digest, target)
	}
	blobs := []ocicfs.MetadataBlob{img.md.Manifest, img.md.Config}
	if img.md.Index != nil {
		blobs = append(blobs, *img.md.Index)
	}
	for _, blob := range blobs {
		if !r.hasBlob(blob.Descriptor.Digest) {
			t.Errorf("image %s: blob %s (%s) is not in the content store", name, blob.Descriptor.Digest, blob.Descriptor.MediaType)
		}
	}
	for i, layer := range img.info.Layers {
		if !r.hasSnapshot(layer.ChainID) {
			t.Errorf("image %s: layer chain %d has no snapshot", name, i)
		}
	}
}

func TestRegisterSurvivesGarbageCollection(t *testing.T) {
	for _, tc := range []struct {
		name      string
		withIndex bool
	}{
		{"manifest image", false},
		{"index image", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newTestRuntime(t, true)
			const name = "registry.example.com/team/app:1"
			img := r.store.add(name, []string{"a", "b", "c"}, tc.withIndex, "")
			target := img.md.Manifest.Descriptor.Digest
			if tc.withIndex {
				target = img.md.Index.Descriptor.Digest
			}

			if err := r.register(name); err != nil {
				t.Fatalf("register: %v", err)
			}
			r.collect(t)
			r.wantRegistered(t, name, img, target)

			// A second registration changes nothing and still succeeds.
			if err := r.register(name); err != nil {
				t.Fatalf("register again: %v", err)
			}
			r.collect(t)
			r.wantRegistered(t, name, img, target)
		})
	}
}

func TestRegisterRefusesConflictingTarget(t *testing.T) {
	r := newTestRuntime(t, true)
	const name = "registry.example.com/team/app:1"
	first := r.store.add(name, []string{"a"}, false, "first")
	if err := r.register(name); err != nil {
		t.Fatalf("register: %v", err)
	}
	second := r.store.add(name, []string{"a", "b"}, false, "second")

	err := r.register(name)
	if !errdefs.IsAlreadyExists(err) {
		t.Fatalf("register over a different image: got %v, want ErrAlreadyExists", err)
	}
	// The refusal comes before anything is written or admitted.
	if d := second.md.Manifest.Descriptor.Digest; r.hasBlob(d) {
		t.Errorf("the refused image's manifest %s is in the content store", d)
	}
	if top := second.info.Layers[1].ChainID; r.hasSnapshot(top) {
		t.Errorf("the refused image's layer chain %s has a snapshot", top)
	}
	r.collect(t)
	r.wantRegistered(t, name, first, first.md.Manifest.Descriptor.Digest)
}

// An image the runtime already records is left alone whatever holds it in
// the store: one loaded from an archive is held under another holder.
func TestRegisterLeavesRecordedImageAlone(t *testing.T) {
	r := newTestRuntime(t, true)
	const name = "registry.example.com/team/app:1"
	img := r.store.add(name, []string{"a", "b"}, false, "")
	if err := r.register(name); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.store.holds = map[digest.Digest][]string{img.info.Root: {"cfs-build-0000"}}
	r.backend.admit = func(string, string, bool) (digest.Digest, error) {
		return "", errors.New("a recorded image must not be admitted again")
	}

	if err := r.register(name); err != nil {
		t.Fatalf("register an image the runtime already records: %v", err)
	}
	r.wantRegistered(t, name, img, img.md.Manifest.Descriptor.Digest)
}

func TestRegisterSharedLayers(t *testing.T) {
	r := newTestRuntime(t, true)
	const baseName, derivedName = "registry.example.com/team/base:1", "registry.example.com/team/app:1"
	base := r.store.add(baseName, []string{"a", "b"}, false, "")
	derived := r.store.add(derivedName, []string{"a", "b", "c"}, false, "")
	for _, name := range []string{baseName, derivedName} {
		if err := r.register(name); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
	}
	r.collect(t)
	r.wantRegistered(t, baseName, base, base.md.Manifest.Descriptor.Digest)
	r.wantRegistered(t, derivedName, derived, derived.md.Manifest.Descriptor.Digest)

	// Removing the derived image takes only what the base does not use.
	if err := r.images.Delete(r.ctx, derivedName); err != nil {
		t.Fatalf("delete %s: %v", derivedName, err)
	}
	r.collect(t)
	r.wantRegistered(t, baseName, base, base.md.Manifest.Descriptor.Digest)
	if top := derived.info.Layers[2].ChainID; r.hasSnapshot(top) {
		t.Errorf("the removed image's own layer chain %s still has a snapshot", top)
	}
}

func TestRegisterBaseAfterDerivedFails(t *testing.T) {
	r := newTestRuntime(t, true)
	const baseName, derivedName = "registry.example.com/team/base:1", "registry.example.com/team/app:1"
	base := r.store.add(baseName, []string{"a", "b"}, false, "")
	r.store.add(derivedName, []string{"a", "b", "c"}, false, "")
	if err := r.register(derivedName); err != nil {
		t.Fatalf("register %s: %v", derivedName, err)
	}

	err := r.register(baseName)
	if !errdefs.IsFailedPrecondition(err) || !strings.Contains(err.Error(), "register this one first") {
		t.Fatalf("register the base after the derived image: got %v, want the unheld-chain error", err)
	}
	if _, err := r.images.Get(r.ctx, baseName); !errdefs.IsNotFound(err) {
		t.Errorf("image record of the refused base: got %v, want ErrNotFound", err)
	}
	r.collect(t)
	if d := base.md.Manifest.Descriptor.Digest; r.hasBlob(d) {
		t.Errorf("the refused base's manifest %s is still in the content store", d)
	}
}

// A hold somebody else has on the base does not stand in for the
// snapshotter's own: it can go while the runtime still has the image.
func TestRegisterIgnoresForeignHold(t *testing.T) {
	r := newTestRuntime(t, true)
	const baseName, derivedName = "registry.example.com/team/base:1", "registry.example.com/team/app:1"
	base := r.store.add(baseName, []string{"a", "b"}, false, "")
	r.store.add(derivedName, []string{"a", "b", "c"}, false, "")
	if err := r.register(derivedName); err != nil {
		t.Fatalf("register %s: %v", derivedName, err)
	}
	r.store.holds[base.info.Root] = []string{"agent"}

	if err := r.register(baseName); !errdefs.IsFailedPrecondition(err) {
		t.Fatalf("register a base only an agent holds: got %v, want ErrFailedPrecondition", err)
	}
}

// A hold under the chain's own holder name does not count either when the
// chain's record does not own it: an admission that finds such a record
// takes the hold only to release it again.
func TestRegisterIgnoresUnownedHold(t *testing.T) {
	r := newTestRuntime(t, true)
	const baseName, derivedName = "registry.example.com/team/base:1", "registry.example.com/team/app:1"
	base := r.store.add(baseName, []string{"a", "b"}, false, "")
	r.store.add(derivedName, []string{"a", "b", "c"}, false, "")
	if err := r.register(derivedName); err != nil {
		t.Fatalf("register %s: %v", derivedName, err)
	}
	r.store.holds[base.info.Root] = []string{snapshot.RecordHolder(base.info.Layers[1].ChainID.String())}

	err := r.register(baseName)
	if !errdefs.IsFailedPrecondition(err) || !strings.Contains(err.Error(), "register this one first") {
		t.Fatalf("register a base whose record owns no hold: got %v, want the unheld-chain error", err)
	}
}

// A record that names a hold the store no longer has protects nothing.
func TestRegisterRefusesRecordWithoutItsHold(t *testing.T) {
	r := newTestRuntime(t, true)
	const first, second = "registry.example.com/team/app:1", "registry.example.com/team/app:debug"
	img := r.store.add(first, []string{"a", "b"}, false, first)
	r.store.add(second, []string{"a", "b"}, false, second)
	if err := r.register(first); err != nil {
		t.Fatalf("register %s: %v", first, err)
	}
	delete(r.store.holds, img.info.Root)

	err := r.register(second)
	if !errdefs.IsFailedPrecondition(err) || !strings.Contains(err.Error(), "the store does not have") {
		t.Fatalf("register over a record whose hold is gone: got %v, want the missing-hold error", err)
	}
	if _, err := r.images.Get(r.ctx, second); !errdefs.IsNotFound(err) {
		t.Errorf("image record of the refused image: got %v, want ErrNotFound", err)
	}
}

// vanishingImages is an image store whose record of every name is created
// by someone else first and removed again before it can be read.
type vanishingImages struct{}

func (vanishingImages) Create(context.Context, images.Image) (images.Image, error) {
	return images.Image{}, errdefs.ErrAlreadyExists
}

func (vanishingImages) Get(context.Context, string) (images.Image, error) {
	return images.Image{}, errdefs.ErrNotFound
}

func TestRecordImageRemovedMeanwhile(t *testing.T) {
	err := recordImage(context.Background(), vanishingImages{}, "registry.example.com/team/app:1", ocispec.Descriptor{Digest: digest.FromString("manifest")})
	if !errdefs.IsAborted(err) {
		t.Fatalf("record an image whose record vanished: got %v, want ErrAborted", err)
	}
}

// Removing the image a chain was first admitted for releases the hold, so a
// second image with the same chain is admitted, and held, in its own right.
func TestRegisterAfterSameChainImageRemoved(t *testing.T) {
	r := newTestRuntime(t, true)
	const first, second = "registry.example.com/team/app:1", "registry.example.com/team/app:debug"
	r.store.add(first, []string{"a", "b"}, false, first)
	img := r.store.add(second, []string{"a", "b"}, false, second)
	if err := r.register(first); err != nil {
		t.Fatalf("register %s: %v", first, err)
	}
	if err := r.images.Delete(r.ctx, first); err != nil {
		t.Fatalf("delete %s: %v", first, err)
	}
	r.collect(t)

	if err := r.register(second); err != nil {
		t.Fatalf("register %s: %v", second, err)
	}
	r.collect(t)
	r.wantRegistered(t, second, img, img.md.Manifest.Descriptor.Digest)
	if holders := r.store.holds[img.info.Root]; len(holders) != 1 {
		t.Errorf("holds on the second image = %v, want the one its record took", holders)
	}
}

// A tag that a pull moves between the reads of one registration must not
// pair one image's metadata with the other's layers.
func TestRegisterTagMovedDuringRegistration(t *testing.T) {
	r := newTestRuntime(t, true)
	const name = "registry.example.com/team/app:1"
	before := r.store.add(name, []string{"a", "b"}, false, "before")
	r.store.afterMetadata = func() {
		r.store.add(name, []string{"x", "y", "z"}, false, "after")
	}

	if err := r.register(name); err != nil {
		t.Fatalf("register: %v", err)
	}
	r.collect(t)
	r.wantRegistered(t, name, before, before.md.Manifest.Descriptor.Digest)
}

// An index the runtime already has may refer to other platforms' manifests
// under keys numbered by an earlier pull. Registering this platform's must
// leave those references, and the blobs they keep, in place.
func TestRegisterKeepsIndexReferences(t *testing.T) {
	r := newTestRuntime(t, true)
	const name = "registry.example.com/team/app:1"
	img := r.store.add(name, []string{"a", "b"}, true, "")
	index := *img.md.Index
	lease, err := r.leases.Create(r.ctx, leases.WithRandomID())
	if err != nil {
		t.Fatalf("create lease: %v", err)
	}
	leased := leases.WithLease(r.ctx, lease.ID)
	if err := content.WriteBlob(leased, r.content, "other", strings.NewReader(otherPlatformBody), otherPlatformManifest); err != nil {
		t.Fatalf("write the other platform's manifest: %v", err)
	}
	// Both numbered keys the index's two entries could have been given.
	other := map[string]string{
		"containerd.io/gc.ref.content.m.0": otherPlatformManifest.Digest.String(),
		"containerd.io/gc.ref.content.m.1": otherPlatformManifest.Digest.String(),
	}
	if err := content.WriteBlob(leased, r.content, "earlier", bytes.NewReader(index.Bytes), index.Descriptor, content.WithLabels(other)); err != nil {
		t.Fatalf("write the index ahead of registration: %v", err)
	}

	if err := r.register(name); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.leases.Delete(r.ctx, lease); err != nil {
		t.Fatalf("delete lease: %v", err)
	}
	r.collect(t)
	r.wantRegistered(t, name, img, index.Descriptor.Digest)
	info, err := r.content.Info(r.ctx, index.Descriptor.Digest)
	if err != nil {
		t.Fatalf("index info: %v", err)
	}
	for key, want := range other {
		if got := info.Labels[key]; got != want {
			t.Errorf("index label %s = %q, want the other platform's reference kept", key, got)
		}
	}
	if !r.hasBlob(otherPlatformManifest.Digest) {
		t.Error("the other platform's manifest was collected")
	}
}

func TestRegisterSameChainDifferentConfig(t *testing.T) {
	r := newTestRuntime(t, true)
	names := []string{"registry.example.com/team/app:1", "registry.example.com/team/app:debug"}
	for i, name := range names {
		img := r.store.add(name, []string{"a", "b"}, false, name)
		if err := r.register(name); err != nil {
			t.Fatalf("register image %d: %v", i, err)
		}
		r.collect(t)
		r.wantRegistered(t, name, img, img.md.Manifest.Descriptor.Digest)
	}
}

func TestRegisterNeedsPreloadedMode(t *testing.T) {
	r := newTestRuntime(t, false)
	const name = "registry.example.com/team/app:1"
	r.store.add(name, []string{"a", "b"}, false, "")

	err := r.register(name)
	if !errdefs.IsFailedPrecondition(err) || !strings.Contains(err.Error(), "-admit=preloaded") {
		t.Fatalf("register against a snapshotter that stages: got %v, want the mode error", err)
	}
	// The runtime drops the snapshot's record at once and the snapshot
	// itself when it next collects garbage.
	r.collect(t)
	if left := r.backend.active(); len(left) != 0 {
		t.Errorf("snapshots left prepared: %v", left)
	}
	if _, err := r.images.Get(r.ctx, name); !errdefs.IsNotFound(err) {
		t.Errorf("image record: got %v, want ErrNotFound", err)
	}
}

func TestRegisterUnknownImage(t *testing.T) {
	r := newTestRuntime(t, true)
	err := r.register("registry.example.com/team/absent:1")
	if !errors.Is(err, ocicfs.ErrNotFound) {
		t.Fatalf("register an image the store does not hold: got %v, want ErrNotFound", err)
	}
	if err := r.content.Walk(r.ctx, func(info content.Info) error {
		return fmt.Errorf("blob %s written for an unknown image", info.Digest)
	}); err != nil {
		t.Error(err)
	}
}

// A blob the runtime already has keeps its labels on a rewrite, so the
// label that roots the snapshots has to be set separately.
func TestRegisterLabelsExistingBlob(t *testing.T) {
	r := newTestRuntime(t, true)
	const name = "registry.example.com/team/app:1"
	img := r.store.add(name, []string{"a", "b"}, false, "")
	config := img.md.Config
	lease, err := r.leases.Create(r.ctx, leases.WithRandomID())
	if err != nil {
		t.Fatalf("create lease: %v", err)
	}
	if err := content.WriteBlob(leases.WithLease(r.ctx, lease.ID), r.content, "earlier", bytes.NewReader(config.Bytes), config.Descriptor); err != nil {
		t.Fatalf("write the config ahead of registration: %v", err)
	}

	if err := r.register(name); err != nil {
		t.Fatalf("register: %v", err)
	}
	if err := r.leases.Delete(r.ctx, lease); err != nil {
		t.Fatalf("delete lease: %v", err)
	}
	info, err := r.content.Info(r.ctx, config.Descriptor.Digest)
	if err != nil {
		t.Fatalf("config info: %v", err)
	}
	top := img.info.Layers[1].ChainID.String()
	if got := info.Labels["containerd.io/gc.ref.snapshot."+registerSnapshotter]; got != top {
		t.Errorf("config snapshot label = %q, want the top chain %s", got, top)
	}
	r.collect(t)
	r.wantRegistered(t, name, img, img.md.Manifest.Descriptor.Digest)
}

// A flag after an image name is refused before anything is opened: the run
// would otherwise use that flag's default store or runtime.
func TestRunRegisterRefusesFlagAfterImage(t *testing.T) {
	var out bytes.Buffer
	missing := filepath.Join(t.TempDir(), "missing")
	refs := []string{"registry.example.com/team/app:1", "-ocicfs-root", missing}
	if status := runRegister(context.Background(), &out, missing, filepath.Join(missing, "containerd.sock"), refs); status != 1 {
		t.Fatalf("exit status = %d, want 1", status)
	}
	if want := "register: -ocicfs-root comes after an image name"; !strings.HasPrefix(out.String(), want) {
		t.Fatalf("output = %q, want it to start with %q", out.String(), want)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Fatalf("the store directory was touched: %v", err)
	}
}

func TestImageName(t *testing.T) {
	const d = "sha256:9068adb8d66e594dab18f3966cdb689359a87d895683651e8a96d8b2fd335cc9"
	for _, tc := range []struct{ ref, want string }{
		{"registry.example.com/team/app:1", "registry.example.com/team/app:1"},
		{"registry.example.com/team/app", "registry.example.com/team/app:latest"},
		{"ubuntu:24.04", "docker.io/library/ubuntu:24.04"},
		{"registry.example.com/team/app@" + d, "registry.example.com/team/app@" + d},
		{"registry.example.com/team/app:1@" + d, "registry.example.com/team/app@" + d},
		{d, ""},
		{"Not A Reference", ""},
	} {
		got, repository, err := imageName(tc.ref)
		if err == nil && !strings.HasPrefix(got, repository) {
			t.Errorf("imageName(%q) repository %q does not start the name %q", tc.ref, repository, got)
		}
		if (err != nil) != (tc.want == "") || got != tc.want {
			t.Errorf("imageName(%q) = %q, %v; want %q", tc.ref, got, err, tc.want)
		}
	}
}

func TestShortestChainFirst(t *testing.T) {
	store := &fakeStore{images: map[string]fakeImage{}, holds: map[digest.Digest][]string{}}
	store.add("derived", []string{"a", "b", "c"}, false, "")
	store.add("base", []string{"a", "b"}, false, "")
	store.add("other", []string{"x", "y", "z"}, false, "")

	got, err := shortestChainFirst(context.Background(), store, []string{"derived", "other", "base"})
	if err != nil {
		t.Fatalf("shortestChainFirst: %v", err)
	}
	if want := []string{"base", "derived", "other"}; !slices.Equal(got, want) {
		t.Errorf("order = %v, want %v", got, want)
	}
	if _, err := shortestChainFirst(context.Background(), store, []string{"base", "absent"}); !errors.Is(err, ocicfs.ErrNotFound) {
		t.Errorf("an image the store does not hold: got %v, want ErrNotFound", err)
	}
}
