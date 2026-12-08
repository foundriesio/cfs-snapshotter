// Copyright (c) Qualcomm Technologies, Inc. and/or its subsidiaries.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"

	contentapi "github.com/containerd/containerd/api/services/content/v1"
	imagesapi "github.com/containerd/containerd/api/services/images/v1"
	leasesapi "github.com/containerd/containerd/api/services/leases/v1"
	snapshotsapi "github.com/containerd/containerd/api/services/snapshots/v1"
	"github.com/containerd/containerd/api/types"
	"github.com/containerd/containerd/v2/core/content"
	contentproxy "github.com/containerd/containerd/v2/core/content/proxy"
	"github.com/containerd/containerd/v2/core/images"
	"github.com/containerd/containerd/v2/core/leases"
	leasesproxy "github.com/containerd/containerd/v2/core/leases/proxy"
	"github.com/containerd/containerd/v2/core/snapshots"
	snapshotsproxy "github.com/containerd/containerd/v2/core/snapshots/proxy"
	"github.com/containerd/containerd/v2/pkg/namespaces"
	"github.com/containerd/containerd/v2/pkg/snapshotters"
	"github.com/containerd/errdefs"
	"github.com/containerd/errdefs/pkg/errgrpc"
	"github.com/distribution/reference"
	"github.com/foundriesio/ocicfs/pkg/ocicfs"
	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"

	"github.com/foundriesio/cfs-snapshotter/internal/snapshot"
)

// registerSnapshotter is the name containerd's configuration gives this
// snapshotter's proxy plugin. The garbage-collection label that ties an
// image's config to its snapshots carries it.
const registerSnapshotter = "cfs"

// registerNamespace is the containerd namespace Docker keeps its images in.
const registerNamespace = "moby"

// storedImages is the subset of ocicfs.Engine registration reads.
type storedImages interface {
	Metadata(ctx context.Context, ref string) (*ocicfs.ImageMetadata, error)
	Inspect(ctx context.Context, ref string) (*ocicfs.ImageInfo, error)
	Holds(ctx context.Context) (map[digest.Digest][]string, error)
}

// imageRecords is the part of the runtime's image store registration uses.
type imageRecords interface {
	Create(ctx context.Context, image images.Image) (images.Image, error)
	Get(ctx context.Context, name string) (images.Image, error)
}

// runtimeStores are the runtime services an image is registered with.
type runtimeStores struct {
	content   content.Store
	images    imageRecords
	snapshots snapshots.Snapshotter
	leases    leases.Manager
}

// runRegister registers each image in refs with the containerd at
// containerdAddress, in Docker's namespace, from the metadata the ocicfs
// store holds, and returns the process exit status. It stops at the first image that
// cannot be registered. Images are taken shortest layer chain first, so a
// base image named together with images built on it is admitted, and held in
// the store, in its own right.
func runRegister(ctx context.Context, w io.Writer, ocicfsRoot, containerdAddress string, refs []string) int {
	if len(refs) == 0 {
		line(w, "register: name at least one image")
		return 1
	}
	// Flag parsing stops at the first image name, so a flag after it would
	// be taken for an image and the run would use that flag's default.
	for _, ref := range refs {
		if strings.HasPrefix(ref, "-") {
			line(w, "register: %s comes after an image name; put every flag before the image names", ref)
			return 1
		}
	}
	engine, err := ocicfs.New(ocicfs.Config{Root: ocicfsRoot})
	if err != nil {
		line(w, "register: create ocicfs engine: %v", err)
		return 1
	}
	conn, err := dialContainerd(containerdAddress)
	if err != nil {
		line(w, "register: connect to containerd at %s: %v", containerdAddress, err)
		return 1
	}
	defer func() {
		if err := conn.Close(); err != nil {
			line(w, "register: close the containerd connection: %v", err)
		}
	}()
	rt := runtimeStores{
		content:   contentproxy.NewContentStore(contentapi.NewContentClient(conn)),
		images:    grpcImages{imagesapi.NewImagesClient(conn)},
		snapshots: snapshotsproxy.NewSnapshotter(snapshotsapi.NewSnapshotsClient(conn), registerSnapshotter),
		leases:    leasesproxy.NewLeaseManager(leasesapi.NewLeasesClient(conn)),
	}
	ctx = namespaces.WithNamespace(ctx, registerNamespace)

	refs, err = shortestChainFirst(ctx, engine, refs)
	if err != nil {
		line(w, "register: %v", err)
		return 1
	}
	for _, ref := range refs {
		name, err := registerUnderLease(ctx, engine, rt, ref)
		if err != nil {
			line(w, "register %s: %v", ref, err)
			return 1
		}
		line(w, "registered %s", name)
	}
	return 0
}

// registerUnderLease registers one image under a containerd lease, so
// garbage collection leaves the blobs and snapshots alone until the image
// record that keeps them exists.
//
// The lease expires on its own after a day, which bounds what a registration
// killed before it could delete the lease leaves behind.
func registerUnderLease(ctx context.Context, engine storedImages, rt runtimeStores, ref string) (name string, err error) {
	lease, err := rt.leases.Create(ctx, leases.WithRandomID(), leases.WithExpiration(24*time.Hour))
	if err != nil {
		return "", fmt.Errorf("create lease: %w", err)
	}
	defer func() {
		// Deleted even when ctx was cancelled.
		if derr := rt.leases.Delete(context.WithoutCancel(ctx), lease); derr != nil {
			err = errors.Join(err, fmt.Errorf("delete lease: %w", derr))
		}
	}()
	return registerImage(leases.WithLease(ctx, lease.ID), engine, rt, ref)
}

// shortestChainFirst orders refs by the number of layers of the images they
// name in the store, keeping the given order among equals.
func shortestChainFirst(ctx context.Context, engine storedImages, refs []string) ([]string, error) {
	layers := make(map[string]int, len(refs))
	for _, ref := range refs {
		info, err := engine.Inspect(ctx, ref)
		if err != nil {
			return nil, err
		}
		layers[ref] = len(info.Layers)
	}
	sorted := slices.Clone(refs)
	slices.SortStableFunc(sorted, func(a, b string) int { return layers[a] - layers[b] })
	return sorted, nil
}

// registerImage makes the image ref names in the ocicfs store known to the
// runtime without any layer blob, and returns the name it is recorded under.
// The runtime ends up in the state a pull of a preloaded image leaves: the
// image's metadata blobs in the content store, one committed snapshot per
// layer chain, and the image record.
//
// An image the runtime already records under that name is left as it is,
// however it got there. Otherwise the blobs go in first, labeled so garbage
// collection follows the record to the config and from the config to the
// top snapshot. Each layer chain is
// then requested through the unpack handshake, which the snapshotter answers
// from the store. The image record is created last, so nothing refers to an
// image whose registration failed part-way. The caller's context must carry
// a lease.
func registerImage(ctx context.Context, engine storedImages, rt runtimeStores, ref string) (string, error) {
	name, repository, err := imageName(ref)
	if err != nil {
		return "", err
	}
	md, err := engine.Metadata(ctx, ref)
	if err != nil {
		return "", err
	}
	manifest := md.Manifest.Descriptor
	// Everything after this names the image by its manifest digest, never
	// by ref again: a tag that a pull moves meanwhile must not mix one
	// image's metadata with another's layers.
	info, err := engine.Inspect(ctx, manifest.Digest.String())
	if err != nil {
		return "", err
	}
	if len(info.Layers) == 0 {
		return "", fmt.Errorf("image has no layers: %w", errdefs.ErrInvalidArgument)
	}
	top := info.Layers[len(info.Layers)-1].ChainID

	target := manifest
	if md.Index != nil {
		// The runtime records what the reference names, as a pull does.
		target = md.Index.Descriptor
	}
	if known, err := imageRecorded(ctx, rt.images, name, target); known || err != nil {
		return name, err
	}

	if err := writeBlob(ctx, rt.content, md.Config, "containerd.io/gc.ref.snapshot."+registerSnapshotter, top.String()); err != nil {
		return "", err
	}
	if err := writeBlob(ctx, rt.content, md.Manifest, "containerd.io/gc.ref.content.config", md.Config.Descriptor.Digest.String()); err != nil {
		return "", err
	}
	if md.Index != nil {
		// The label key carries the manifest's digest, so it never replaces
		// a reference an index the runtime already has keeps to another
		// manifest: the runtime numbers its own keys, and which number an
		// entry got depends on how the index was pulled.
		label := "containerd.io/gc.ref.content.m." + manifest.Digest.Encoded()
		if err := writeBlob(ctx, rt.content, *md.Index, label, manifest.Digest.String()); err != nil {
			return "", err
		}
	}

	parent := ""
	for _, layer := range info.Layers {
		if err := admitChain(ctx, rt.snapshots, repository+"@"+manifest.Digest.String(), manifest.Digest, layer.ChainID, parent); err != nil {
			return "", err
		}
		parent = layer.ChainID.String()
	}
	if err := checkHeld(ctx, engine, rt.snapshots, top); err != nil {
		return "", err
	}
	if err := recordImage(ctx, rt.images, name, target); err != nil {
		return "", err
	}
	return name, nil
}

// imageName returns the name the runtime records an image under for ref,
// and the fully qualified repository that name starts with. The name carries
// the digest when ref pins one and the tag otherwise. A bare digest names no
// repository and is refused.
func imageName(ref string) (name, repository string, err error) {
	if _, err := digest.Parse(ref); err == nil {
		return "", "", fmt.Errorf("a bare digest names no image; give the repository as well (name@%s): %w", ref, errdefs.ErrInvalidArgument)
	}
	named, err := reference.ParseNormalizedNamed(ref)
	if err != nil {
		return "", "", fmt.Errorf("parse image reference: %w", err)
	}
	repository = reference.TrimNamed(named).String()
	if canonical, ok := named.(reference.Canonical); ok {
		return repository + "@" + canonical.Digest().String(), repository, nil
	}
	return reference.TagNameOnly(named).String(), repository, nil
}

// writeBlob puts a metadata blob in the content store and sets one
// garbage-collection label on it. The label is set in a second step because
// writing a blob the store already has leaves that blob's labels untouched.
func writeBlob(ctx context.Context, cs content.Store, blob ocicfs.MetadataBlob, label, value string) error {
	desc := blob.Descriptor
	if err := content.WriteBlob(ctx, cs, "cfs-register-"+desc.Digest.String(), bytes.NewReader(blob.Bytes), desc); err != nil {
		return fmt.Errorf("write %s to the content store: %w", desc.Digest, err)
	}
	info := content.Info{Digest: desc.Digest, Labels: map[string]string{label: value}}
	if _, err := cs.Update(ctx, info, "labels."+label); err != nil {
		return fmt.Errorf("label %s in the content store: %w", desc.Digest, err)
	}
	return nil
}

// admitChain requests one layer chain as a committed snapshot through the
// unpack handshake. The snapshotter answers ErrAlreadyExists once the chain
// is recorded from the store, and so does the runtime for a chain it already
// knows, adding it to the lease either way. Any other answer means the chain
// was not admitted: mounts mean the snapshotter prepared a snapshot for
// layer content to be applied into, which registration never supplies.
func admitChain(ctx context.Context, sn snapshots.Snapshotter, imageRef string, manifest, chain digest.Digest, parent string) error {
	key := fmt.Sprintf(snapshots.UnpackKeyFormat, strconv.FormatInt(time.Now().UnixNano(), 36), chain)
	_, err := sn.Prepare(ctx, key, parent, snapshots.WithLabels(map[string]string{
		snapshots.LabelSnapshotRef:             chain.String(),
		snapshotters.TargetRefLabel:            imageRef,
		snapshotters.TargetManifestDigestLabel: manifest.String(),
	}))
	if errdefs.IsAlreadyExists(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("admit layer chain %s: %w", chain, err)
	}
	err = fmt.Errorf("layer chain %s was not admitted from the ocicfs store; registration needs the snapshotter in -admit=preloaded mode: %w", chain, errdefs.ErrFailedPrecondition)
	if rerr := sn.Remove(context.WithoutCancel(ctx), key); rerr != nil {
		err = errors.Join(err, fmt.Errorf("remove the unused snapshot %q: %w", key, rerr))
	}
	return err
}

// checkHeld verifies that the snapshot record of the layer chain top holds
// an image in the store, which is what keeps the content a registered image
// mounts from being removed there. The snapshotter takes that hold, under a
// name derived from the chain, when it first admits the chain as an image's
// last, and writes it on the record. A chain the runtime already had as a
// lower part of a larger image was never admitted as a last chain, so its
// record holds nothing.
//
// The record is asked rather than the store alone, because a hold in the
// store proves nothing by itself: an admission takes the hold before it
// finds a record that does not own it, and releases it again afterwards.
// The record is read through the runtime, which is what decides the record
// the chain stands for and keeps it while the caller's lease lasts.
func checkHeld(ctx context.Context, engine storedImages, sn snapshots.Snapshotter, top digest.Digest) error {
	info, err := sn.Stat(ctx, top.String())
	if err != nil {
		return fmt.Errorf("read the snapshot record of layer chain %s: %w", top, err)
	}
	root, holder := snapshot.HeldImage(info.Labels)
	if root == "" || holder != snapshot.RecordHolder(top.String()) {
		return fmt.Errorf("the snapshotter holds no image for layer chain %s: the runtime already had the chain, as part of an image built on this one or of an image loaded under another name; remove that image from the runtime and register this one first: %w", top, errdefs.ErrFailedPrecondition)
	}
	holds, err := engine.Holds(ctx)
	if err != nil {
		return fmt.Errorf("read the store's holds: %w", err)
	}
	if !slices.Contains(holds[digest.Digest(root)], holder) {
		return fmt.Errorf("the snapshot record of layer chain %s names a hold on image %s that the store does not have: %w", top, root, errdefs.ErrFailedPrecondition)
	}
	return nil
}

// imageRecorded reports whether the runtime records name as target. A record
// pointing elsewhere is an error, because replacing it would silently drop
// the image it names.
func imageRecorded(ctx context.Context, is imageRecords, name string, target ocispec.Descriptor) (bool, error) {
	existing, err := is.Get(ctx, name)
	if errdefs.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read image record %s: %w", name, err)
	}
	if existing.Target.Digest != target.Digest {
		return false, fmt.Errorf("image %s is already registered as %s, not %s; remove it from the runtime first: %w", name, existing.Target.Digest, target.Digest, errdefs.ErrAlreadyExists)
	}
	return true, nil
}

// recordImage creates the image record name pointing at target. Losing the
// creation to a concurrent registration of the same image is not an error.
// Losing it to a record that is gone again by the time it is read is one:
// the runtime then has no record of the image.
func recordImage(ctx context.Context, is imageRecords, name string, target ocispec.Descriptor) error {
	_, err := is.Create(ctx, images.Image{Name: name, Target: target})
	if errdefs.IsAlreadyExists(err) {
		known, err := imageRecorded(ctx, is, name, target)
		if err == nil && !known {
			err = fmt.Errorf("image record %s was removed while it was being registered; register the image again: %w", name, errdefs.ErrAborted)
		}
		return err
	}
	if err != nil {
		return fmt.Errorf("create image record %s: %w", name, err)
	}
	return nil
}

// grpcImages is the runtime's image service reduced to the two calls
// registration makes.
type grpcImages struct {
	client imagesapi.ImagesClient
}

func (g grpcImages) Create(ctx context.Context, image images.Image) (images.Image, error) {
	_, err := g.client.Create(ctx, &imagesapi.CreateImageRequest{Image: &imagesapi.Image{
		Name: image.Name,
		Target: &types.Descriptor{
			MediaType: image.Target.MediaType,
			Digest:    image.Target.Digest.String(),
			Size:      image.Target.Size,
		},
	}})
	if err != nil {
		return images.Image{}, errgrpc.ToNative(err)
	}
	return image, nil
}

func (g grpcImages) Get(ctx context.Context, name string) (images.Image, error) {
	resp, err := g.client.Get(ctx, &imagesapi.GetImageRequest{Name: name})
	if err != nil {
		return images.Image{}, errgrpc.ToNative(err)
	}
	target := resp.GetImage().GetTarget()
	return images.Image{Name: name, Target: ocispec.Descriptor{
		MediaType: target.GetMediaType(),
		Digest:    digest.Digest(target.GetDigest()),
		Size:      target.GetSize(),
	}}, nil
}
