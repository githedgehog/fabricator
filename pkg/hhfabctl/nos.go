// Copyright 2026 Hedgehog
// SPDX-License-Identifier: Apache-2.0

package hhfabctl

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	fmeta "go.githedgehog.com/fabric/api/meta"
	"go.githedgehog.com/fabric/pkg/boot"
	"go.githedgehog.com/fabric/pkg/util/kubeutil"
	fabapi "go.githedgehog.com/fabricator/api/fabricator/v1beta1"
	"go.githedgehog.com/fabricator/pkg/fab/comp"
	"go.githedgehog.com/fabricator/pkg/fab/comp/fabric"
	coreapi "k8s.io/api/core/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/file"
	"oras.land/oras-go/v2/errdef"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"
	"oras.land/oras-go/v2/registry/remote/retry"
	kclient "sigs.k8s.io/controller-runtime/pkg/client"
)

// nosArtifactType is what oras push uses by default, so manually pushed NOS images look the same
const nosArtifactType = "application/vnd.unknown.artifact.v1"

// NOSVersions prints the NOS versions the fabric uses and whether they're uploaded to the control node registry
func NOSVersions(ctx context.Context) error {
	kube, err := kubeutil.NewClient(ctx, "", fabapi.AddToScheme, coreapi.AddToScheme)
	if err != nil {
		return fmt.Errorf("creating k8s client: %w", err)
	}

	bootCfg, registry, err := getNOSBootConfig(ctx, kube)
	if err != nil {
		return err
	}

	client, err := newRegistryClient(ctx, kube, registry, comp.RegistryUserReader, comp.RegistryUserReaderSecret)
	if err != nil {
		return err
	}

	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	if _, err := fmt.Fprintln(w, "NOS\tVERSION\tUPLOADED"); err != nil {
		return fmt.Errorf("writing header: %w", err)
	}

	for _, nosType := range slices.Sorted(maps.Keys(bootCfg.NOSVersions)) {
		version := bootCfg.NOSVersions[nosType]

		repo, err := newRegistryRepo(bootCfg.NOSRepos[nosType], client)
		if err != nil {
			return err
		}

		uploaded, err := tagExists(ctx, repo, version)
		if err != nil {
			return fmt.Errorf("checking NOS %s %s: %w", nosType, version, err)
		}

		uploadedStr := "no"
		if uploaded {
			uploadedStr = "yes"
		}

		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n", nosType, version, uploadedStr); err != nil {
			return fmt.Errorf("writing NOS %s: %w", nosType, err)
		}
	}

	if err := w.Flush(); err != nil {
		return fmt.Errorf("flushing output: %w", err)
	}

	return nil
}

type NOSUploadOpts struct {
	Type    string
	Version string
	File    string
}

// NOSUpload uploads a NOS image to the control node registry, an already uploaded version can't be replaced as the
// boot server caches them by version
func NOSUpload(ctx context.Context, opts NOSUploadOpts) error {
	nosType := fmeta.NOSType(opts.Type)
	if opts.Version == "" {
		return errors.New("version is required") //nolint:err113
	}

	path, err := filepath.Abs(opts.File)
	if err != nil {
		return fmt.Errorf("getting absolute path of %s: %w", opts.File, err)
	}
	if stat, err := os.Stat(path); err != nil {
		return fmt.Errorf("checking file: %w", err)
	} else if !stat.Mode().IsRegular() {
		return fmt.Errorf("not a regular file: %s", path) //nolint:err113
	}

	kube, err := kubeutil.NewClient(ctx, "", fabapi.AddToScheme, coreapi.AddToScheme)
	if err != nil {
		return fmt.Errorf("creating k8s client: %w", err)
	}

	bootCfg, registry, err := getNOSBootConfig(ctx, kube)
	if err != nil {
		return err
	}

	ref, err := getNOSRepo(bootCfg, nosType)
	if err != nil {
		return err
	}

	client, err := newRegistryClient(ctx, kube, registry, comp.RegistryUserWriter, comp.RegistryUserWriterSecret)
	if err != nil {
		return err
	}

	repo, err := newRegistryRepo(ref, client)
	if err != nil {
		return err
	}

	exists, err := tagExists(ctx, repo, opts.Version)
	if err != nil {
		return fmt.Errorf("checking NOS %s %s: %w", nosType, opts.Version, err)
	}
	if exists {
		return fmt.Errorf("NOS %s %s is already uploaded and can't be replaced", nosType, opts.Version) //nolint:err113
	}

	if expected := bootCfg.NOSVersions[nosType]; opts.Version != expected {
		slog.Warn("Uploading a NOS version the fabric doesn't use, switches only get it once it's set in the Fabricator overrides",
			"nos", nosType, "version", opts.Version, "expected", expected)
	}

	slog.Info("Uploading NOS", "nos", nosType, "version", opts.Version, "file", path)

	if err := pushFile(ctx, repo, opts.Version, path); err != nil {
		return fmt.Errorf("uploading NOS %s %s: %w", nosType, opts.Version, err)
	}

	slog.Info("Uploaded NOS", "nos", nosType, "version", opts.Version)

	return nil
}

type NOSDeleteOpts struct {
	Type    string
	Version string
}

// NOSDelete deletes a NOS image from the control node registry, the boot server keeps its cached copy if it already has
// one
func NOSDelete(ctx context.Context, opts NOSDeleteOpts) error {
	nosType := fmeta.NOSType(opts.Type)
	if opts.Version == "" {
		return errors.New("version is required") //nolint:err113
	}

	kube, err := kubeutil.NewClient(ctx, "", fabapi.AddToScheme, coreapi.AddToScheme)
	if err != nil {
		return fmt.Errorf("creating k8s client: %w", err)
	}

	bootCfg, registry, err := getNOSBootConfig(ctx, kube)
	if err != nil {
		return err
	}

	ref, err := getNOSRepo(bootCfg, nosType)
	if err != nil {
		return err
	}

	client, err := newRegistryClient(ctx, kube, registry, comp.RegistryUserWriter, comp.RegistryUserWriterSecret)
	if err != nil {
		return err
	}

	repo, err := newRegistryRepo(ref, client)
	if err != nil {
		return err
	}

	desc, err := repo.Resolve(ctx, opts.Version)
	if errors.Is(err, errdef.ErrNotFound) {
		return fmt.Errorf("NOS %s %s isn't uploaded", nosType, opts.Version) //nolint:err113
	} else if err != nil {
		return fmt.Errorf("resolving NOS %s %s: %w", nosType, opts.Version, err)
	}

	if opts.Version == bootCfg.NOSVersions[nosType] {
		slog.Warn("Deleting the NOS version the fabric uses, the boot server keeps its copy if it's already cached",
			"nos", nosType, "version", opts.Version)
	}

	if err := repo.Delete(ctx, desc); err != nil {
		return fmt.Errorf("deleting NOS %s %s: %w", nosType, opts.Version, err)
	}

	slog.Info("Deleted NOS", "nos", nosType, "version", opts.Version)

	return nil
}

func getNOSRepo(bootCfg *boot.ServerConfig, nosType fmeta.NOSType) (string, error) {
	ref, ok := bootCfg.NOSRepos[nosType]
	if !ok {
		types := make([]string, 0, len(bootCfg.NOSRepos))
		for _, t := range slices.Sorted(maps.Keys(bootCfg.NOSRepos)) {
			types = append(types, string(t))
		}

		return "", fmt.Errorf("NOS %q isn't used by the fabric, expected one of: %s", nosType, strings.Join(types, ", ")) //nolint:err113
	}

	return ref, nil
}

// getNOSBootConfig returns the NOS repos and versions the boot server uses, from the versions calculated by the running
// controller and not by this binary, and the registry they're in
func getNOSBootConfig(ctx context.Context, kube kclient.Client) (*boot.ServerConfig, string, error) {
	f := &fabapi.Fabricator{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: comp.FabName, Namespace: comp.FabNamespace}, f); err != nil {
		return nil, "", fmt.Errorf("getting fabricator: %w", err)
	}

	if len(f.Status.Versions.Fabric.NOS) == 0 {
		return nil, "", errors.New("fabricator status has no NOS versions yet") //nolint:err113
	}

	bootCfg, err := fabric.GetFabricBootConfig(*f)
	if err != nil {
		return nil, "", fmt.Errorf("getting boot config: %w", err)
	}

	registry, err := comp.RegistryURL(*f)
	if err != nil {
		return nil, "", fmt.Errorf("getting registry URL: %w", err)
	}

	return bootCfg, registry, nil
}

// newRegistryClient authenticates as the user with credentials from its secret and trusts the fab CA, so it works off
// the control node as well
func newRegistryClient(ctx context.Context, kube kclient.Client, registry, user, secretName string) (*auth.Client, error) {
	secret := &coreapi.Secret{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: secretName, Namespace: comp.FabNamespace}, secret); err != nil {
		return nil, fmt.Errorf("getting registry user secret: %w", err)
	}

	password, ok := secret.Data[comp.BasicAuthPasswordKey]
	if !ok {
		return nil, errors.New("registry user secret missing password") //nolint:err113
	}

	caCM := &coreapi.ConfigMap{}
	if err := kube.Get(ctx, kclient.ObjectKey{Name: comp.FabCAConfigMap, Namespace: comp.FabNamespace}, caCM); err != nil {
		return nil, fmt.Errorf("getting fab CA: %w", err)
	}

	rootCAs := x509.NewCertPool()
	if !rootCAs.AppendCertsFromPEM([]byte(caCM.Data[comp.FabCAConfigMapKey])) {
		return nil, errors.New("no fab CA certificates found") //nolint:err113
	}

	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    rootCAs,
	}

	return &auth.Client{
		Client: &http.Client{Transport: retry.NewTransport(transport)},
		Cache:  auth.NewCache(),
		Credential: auth.StaticCredential(registry, auth.Credential{
			Username: user,
			Password: string(password),
		}),
	}, nil
}

func newRegistryRepo(ref string, client *auth.Client) (*remote.Repository, error) {
	repo, err := remote.NewRepository(ref)
	if err != nil {
		return nil, fmt.Errorf("creating registry repo %s: %w", ref, err)
	}
	repo.Client = client

	return repo, nil
}

func tagExists(ctx context.Context, repo *remote.Repository, tag string) (bool, error) {
	if _, err := repo.Resolve(ctx, tag); err != nil {
		if errors.Is(err, errdef.ErrNotFound) {
			return false, nil
		}

		return false, fmt.Errorf("resolving %s: %w", tag, err)
	}

	return true, nil
}

// pushFile pushes a single file artifact the same way as oras push, the boot server expects exactly one file with the
// title annotation set
func pushFile(ctx context.Context, repo oras.Target, tag, path string) error {
	tmp, err := os.MkdirTemp("", "hhfabctl-nos-*")
	if err != nil {
		return fmt.Errorf("creating temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	fs, err := file.New(tmp)
	if err != nil {
		return fmt.Errorf("creating file store: %w", err)
	}
	defer fs.Close()

	layer, err := fs.Add(ctx, filepath.Base(path), "", path)
	if err != nil {
		return fmt.Errorf("adding file: %w", err)
	}

	manifest, err := oras.PackManifest(ctx, fs, oras.PackManifestVersion1_1, nosArtifactType, oras.PackManifestOptions{
		Layers: []ocispec.Descriptor{layer},
	})
	if err != nil {
		return fmt.Errorf("packing manifest: %w", err)
	}

	if err := fs.Tag(ctx, manifest, tag); err != nil {
		return fmt.Errorf("tagging manifest: %w", err)
	}

	if _, err := oras.Copy(ctx, fs, tag, repo, tag, oras.DefaultCopyOptions); err != nil {
		return fmt.Errorf("pushing: %w", err)
	}

	return nil
}
