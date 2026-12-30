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

Set the new version in `deploy/tagnudge.yaml` and merge that. Then tag what was
merged:

```
git fetch origin && git tag v0.1.0 origin/main && git push origin v0.1.0
```

`.github/workflows/release.yml` runs the tests, publishes the image for amd64 and
arm64 to `ghcr.io/postmaxin/tagnudge`, and then creates the GitHub release with
the manifests.

After the first release only: GitHub creates the package as private, so
[make it public](https://docs.github.com/en/packages/learn-github-packages/configuring-a-packages-access-control-and-visibility),
and check that `docker pull` works without a login.
