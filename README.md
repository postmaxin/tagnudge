# tagnudge

tagnudge redeploys Flux HelmReleases when the digest behind a floating image tag
(`latest`, `main`, `1.2`) moves, so it needs Flux's
[helm-controller](https://fluxcd.io/flux/components/helm/). It redeploys nothing
else: not plain manifests, not releases installed with the `helm` command.

## Example

```yaml
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: app
  namespace: apps
  annotations:
    tagnudge.crackerjack.im/enabled: "true" # follow every floating tag
    # Optional: follow only these registries or repositories.
    tagnudge.crackerjack.im/images: "registry.example.com,docker.io/library/redis"
spec:
  interval: 10m
  chart: {spec: {chart: app, sourceRef: {kind: HelmRepository, name: example}}}
  values:
    image: {pullPolicy: Always} # required; the key depends on your chart
```

## Requirements

- Flux [helm-controller](https://fluxcd.io/flux/components/helm/) and its
  [HelmRelease](https://fluxcd.io/flux/components/helm/helmreleases/) `v2` API.
  If you already run Flux, there is nothing to install.
- Kubernetes 1.30+, for
  [ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/).
- Optional: [Prometheus Operator](https://prometheus-operator.dev/), for the
  ServiceMonitor only.

No Flux yet? See the [official install](https://fluxcd.io/flux/installation/), or
use the Flux community's
[Helm chart](https://github.com/fluxcd-community/helm-charts/tree/main/charts/flux2)
(best-effort, not from the Flux project). **Only on a cluster without Flux** (it
would turn controllers off on an existing one), this installs just
helm-controller and source-controller:

```
helm upgrade --install flux oci://ghcr.io/fluxcd-community/charts/flux2 \
  --namespace flux-system --create-namespace \
  --set imageAutomationController.create=false \
  --set imageReflectionController.create=false \
  --set kustomizeController.create=false \
  --set notificationController.create=false
```

## Install

1. Download `admission-policy.yaml` and `tagnudge.yaml` from the
   [latest release](https://github.com/postmaxin/tagnudge/releases/latest).
   Without Prometheus Operator, delete the ServiceMonitor in `tagnudge.yaml`.
2. `kubectl apply -f admission-policy.yaml`
   ([why](docs/admission-policy.md)), then `kubectl apply -f tagnudge.yaml`.
3. For private registries, add [credentials](docs/registry.md).
4. It starts with `--dry-run`. Check the logs and metrics, then remove the flag,
   never without the admission policy in place.

## How it works

Every sweep, tagnudge asks each image's registry for the tag's digest. On an
opted-in release it server-side applies a `spec.postRenderers` patch that puts a
hash of the digests on the pod template. When a digest moves, the hash changes
and helm-controller upgrades the release.

## Or use Flux's image automation

Flux can follow a moving tag too: an
[ImagePolicy](https://fluxcd.io/flux/components/image/imagepolicies/#digest-reflection)
with `digestReflectionPolicy: Always` reads its digest, and an
[ImageUpdateAutomation](https://fluxcd.io/flux/components/image/imageupdateautomations/)
commits that to Git. Use it if you want Git to record every digest, or to pick
new version tags. tagnudge is for when pushing the tag is the deployment: one
annotation, and no commits.

## Flags and metrics

- `--interval` (`5m`), `--listen` (`:8080`), `--dry-run`, `--kubeconfig`
- `--resolve-timeout` (`30s`), `--insecure-registries`, `--mirror` (none),
  `--mirrored-registries`: see [registries](docs/registry.md)
- `--helmrelease-version` (`v2`)

`/metrics` has, each prefixed `tagnudge_`: `image_outdated`,
`image_tag_digest_since_timestamp_seconds`, `image_resolve_failed`,
`images_tracked`, `nudge_total{result}`, `nudge_changes_total`,
`last_sweep_timestamp_seconds`, `sweep_failures_total`
([what they mean](docs/operations.md#metrics)).

## Limits

- Every followed container needs `imagePullPolicy: Always`, or the whole release
  is skipped.
- An opted-in release must have no `postRenderers` of its own.
- The first nudge of a release rolls its pods once.
- Only Deployments, StatefulSets and DaemonSets. Digest-pinned images are ignored.
- It upgrades even to a [broken image](docs/operations.md#helm-remediation).
- It has not been tried against a real helm-controller.

More: [operations, opting out, troubleshooting](docs/operations.md) ·
[development](docs/development.md)

## License

[Apache-2.0](LICENSE)
