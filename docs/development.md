# Development

`go test ./...` runs everything. Two suites, in `deploy/` (the admission policy)
and `internal/nudge/`, need a real API server and find it through
`KUBEBUILDER_ASSETS`. Without that variable they are skipped, or fail if `CI` is
set. CI uses Kubernetes 1.35:

```
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3 use 1.35.x -p path)"
go test ./...
```

Both use the HelmRelease CRD in `internal/apitest/testdata/`.

## Releasing

Set the new version in `deploy/tagnudge.yaml`, merge that, then push the tag:

```
git tag v0.1.0 && git push origin v0.1.0
```

`.github/workflows/release.yml` runs the tests and publishes the image for amd64
and arm64 to `ghcr.io/postmaxin/tagnudge`, as that version and as `latest`.
