# tagnudge

A small controller for the meky k3s cluster. It redeploys Helm releases when
the digest behind a floating image tag moves.

- **Sweeps everything.** It lists the images of every Deployment, StatefulSet
  and DaemonSet, resolves each tag's digest with a manifest HEAD (upstream
  tags through zot, see below), and reports
  staleness as Prometheus metrics. Images pinned by digest are skipped.
- **Acts narrowly.** Only HelmReleases annotated
  `tagnudge.crackerjack.im/enabled: "true"` are nudged, and only for images
  from `oci.crackerjack.net` unless
  `tagnudge.crackerjack.im/extra-images` adds more (comma-separated registry
  hosts or full repository prefixes, e.g. `index.docker.io/library/postgres`;
  Docker Hub short names are not expanded).
- **Nudge.** Server-side apply (field manager `tagnudge`, no force) of a
  `spec.postRenderers[].kustomize.patches` entry that adds the pod-template
  annotation `tagnudge.crackerjack.im/digests: <hash>`. The hash is derived
  from the current digests, so re-asserting every sweep does not roll pods.
  An SSA conflict means the release owns its own `postRenderers`; it is
  reported, not forced.
- **`imagePullPolicy: Always` is required** on every in-scope container. With
  `IfNotPresent` (the default for tags other than `latest`), a rolled pod on a
  node that has the old image keeps running it, and nothing retries. Such a
  release is left alone: the reason is logged each sweep and counted as
  `tagnudge_nudge_total{result="skipped_pull_policy"}`.

Design: `docs/superpowers/specs/2026-11-13-meky-ci-design.md` in
postmaxin/network.

## Running

```
tagnudge [--interval 5m] [--listen :8080] [--own-registry oci.crackerjack.net]
         [--insecure-registries host,...] [--helmrelease-version v2] [--resolve-timeout 30s]
         [--mirror oci.crackerjack.net] [--mirrored-registries host,...]
         [--dry-run] [--kubeconfig path]
```

Endpoints: `/metrics`, `/healthz`, `/readyz` (fails until a sweep has succeeded,
and again if none has in 3 intervals). `--dry-run` sends server-side dry-run
applies, so conflicts and validation errors show up without changing anything.
Example manifests are in `deploy/`: `admission-policy.yaml` first, then
`tagnudge.yaml` (RBAC, Deployment, Service, ServiceMonitor). Releases opted in
should carry no `postRenderers` of their own.

### Admission policy (required without `--dry-run`)

RBAC cannot limit `patch` to a field, so tagnudge's ServiceAccount could rewrite
any HelmRelease's chart or values, which amounts to cluster-admin.
`deploy/admission-policy.yaml` is a ValidatingAdmissionPolicy (Kubernetes 1.30+)
that lets that account write one thing: tagnudge's own patch list in
`spec.postRenderers`, on a release that is already opted in. It applies to
`system:serviceaccount:tagnudge:tagnudge` and to `helm.toolkit.fluxcd.io/v2`
only, so change it along with the ServiceAccount or `--helmrelease-version`.

What a stolen token can still do: roll the pods of opted-in releases as often as
it likes (each one a Helm upgrade, hooks included), hold back their nudges by
writing a stale hash or leaving out a workload, and read every pod and
HelmRelease spec, inline values included.

It cannot forge `managedFields`. Server-side apply deletes a field when its
recorded owner stops sending it, so a forged entry could make someone else's
next apply delete `spec.values`, or make every later nudge conflict. Other
managers' entries must stay as they are, and tagnudge gets only the entry its
own apply records. Three small edits remain possible. It can drop its own entry
or change that entry's time (the tests check that the next nudge still works),
and it can round an integer above 2^53 in `values` to the nearest float.

### Helm remediation

tagnudge upgrades a release whenever its tag moves, including to a broken
image. With `spec.upgrade.remediation.retries` set, helm-controller may repeat
the failing upgrade and roll the pods each time; with `-1` there is no limit.
Keep `retries` small (or unset) on opted-in releases. This has not been tried
against a real helm-controller.

### Opting out

Removing `tagnudge.crackerjack.im/enabled` only stops further nudges. The
`postRenderers` entry and its hash stay on the release, and re-applying a
manifest without `postRenderers` keeps them. To remove them, after removing the
annotation (and only if the release has no `postRenderers` of its own):

```
kubectl -n NAMESPACE patch helmrelease NAME --type=json \
  -p='[{"op":"remove","path":"/spec/postRenderers"}]'
```

The pods roll once, when the pod-template annotation goes.

### Troubleshooting

**Every nudge of one release fails with `result="error"`, and the log says
"managedFields may only gain tagnudge's own server-side apply entry".** The
release probably has no `managedFields` at all. The API server then adds an
entry named `before-first-apply` for everything already in the release, and the
admission policy does not let tagnudge add that. List the opted-in releases in
that state with:

```
kubectl get hr -A -o json --show-managed-fields \
  | jq -r '.items[] | select((.metadata.managedFields | length == 0)
      and .metadata.annotations["tagnudge.crackerjack.im/enabled"] == "true")
      | .metadata.namespace + "/" + .metadata.name'
```

One server-side apply by an admin fixes the release for good. Send it to the API
directly, as below. On a release that is already opted in, it restates the
opt-in annotation and changes nothing else. Use it only on those: on any other
release it sets the annotation, which opts the release in, and with a mistyped
name it would create a new, empty HelmRelease. The first line stops in both
cases:

```
NS=NAMESPACE HR=NAME
[ "$(kubectl -n "$NS" get hr "$HR" -o jsonpath='{.metadata.annotations.tagnudge\.crackerjack\.im/enabled}')" = true ] || { echo "not an opted-in release"; exit 1; }
kubectl proxy --port=8901 & sleep 1
curl -sS -X PATCH -H 'Content-Type: application/apply-patch+yaml' --data-binary @- \
  "http://127.0.0.1:8901/apis/helm.toolkit.fluxcd.io/v2/namespaces/$NS/helmreleases/$HR?fieldManager=admin" <<EOF
apiVersion: helm.toolkit.fluxcd.io/v2
kind: HelmRelease
metadata:
  name: $HR
  namespace: $NS
  annotations:
    tagnudge.crackerjack.im/enabled: "true"
EOF
kill %1
```

**Do not use `kubectl apply --server-side` for this.** On a release that was made
with plain `kubectl apply`, it deletes every field the new manifest leaves out.
In a test, this short manifest deleted the whole `spec`.

After this apply the `admin` manager co-owns the opt-in annotation. Plain
`kubectl apply` (what meky uses) still removes it when it leaves the manifest; a
server-side apply by another manager would not, so opt out by deleting the
annotation by hand there.

### Registry credentials (required)

zot allows no anonymous reads, so without credentials every HEAD to
`oci.crackerjack.net` fails with 401 and no release is ever nudged. tagnudge
uses the standard docker keychain: mount a `config.json` and point
`DOCKER_CONFIG` at its directory (the example Deployment mounts the Secret
`tagnudge-registry` at `/registry`). Create it from the read-only `cluster`
account without printing the password, on meky:

```
kubectl create namespace tagnudge --dry-run=client -o yaml | kubectl apply -f -
kubectl -n oci get secret zot-machine-accounts -o jsonpath='{.data.cluster-password}' \
  | base64 -d | python3 deploy/registry-config.py oci.crackerjack.net \
  | kubectl -n tagnudge create secret generic tagnudge-registry --from-file=config.json=/dev/stdin
```

### Upstream tags go through zot

Nodes pull upstream images through zot's on-demand sync, so tagnudge asks zot
too: `X/repo:tag` is looked up as `oci.crackerjack.net/X/repo:tag` for the
hosts in `--mirrored-registries` (default `docker.io`, `ghcr.io`, `quay.io`,
`registry.k8s.io`, `nvcr.io`; keep it in step with zot's sync list). The HEAD
makes zot recheck the upstream (at most every `manifestCheckInterval`, 5m) and
copy a moved image before answering, so expect zot to hold the newest image of
every floating tag in the cluster. There is no fallback to the upstream: if zot
cannot answer, the tag counts as unresolved and releases that depend on it are
skipped. Registries zot does not mirror are contacted directly.

Credentials go over HTTPS: go-containerregistry picks plain HTTP only for
registry names that are an RFC1918 address literal, `localhost` or `*.local`,
so `oci.crackerjack.net/...` uses TLS (through Traefik). Do not put
`oci.crackerjack.net` in `--insecure-registries`. Registries that are
not mirrored are contacted anonymously. Each tag lookup has its own timeout
(`--resolve-timeout`, default 30s), so a hung upstream registry fails only
that tag, and releases that depend on it are skipped for that sweep.

No `imagePullSecrets` are needed on meky: its nodes pull `oci.crackerjack.net`
through containerd's registry config with the `cluster` account. Other clusters
need a pull secret for the tagnudge image itself.

Metrics: `tagnudge_image_outdated`, `tagnudge_image_tag_digest_since_timestamp_seconds`,
`tagnudge_image_resolve_failed`, `tagnudge_nudge_total{result}` (every pass,
no-ops included), `tagnudge_nudge_changes_total` (applies that changed a hash,
also logged as "tagnudge changed release"; never counted in `--dry-run`),
`tagnudge_last_sweep_timestamp_seconds`, `tagnudge_sweep_failures_total`,
`tagnudge_images_tracked`.

Notes: an image counts as outdated when a digest any of its pods reports differs from
the tag's manifest digest (the index digest for multi-arch tags, which is what
containerd records for tag pulls; verify on a real node before trusting the
alert). When they differ, both manifests are fetched and compared: a push that
changed only attestations (same image configs) is not outdated. The answer is
kept in memory, so after a restart such a workload can show as outdated again
if the registry has already garbage collected the older manifest. The first sweep after opting a release in rolls its pods once, since
the annotation did not exist before.

## Testing

`go test ./...` runs everything. Two suites, in `deploy/` (the admission policy)
and `internal/nudge/`, need a real API server and find it through
`KUBEBUILDER_ASSETS`. Without that variable they are skipped, or fail if `CI` is
set. Kubernetes 1.35 matches meky:

```
export KUBEBUILDER_ASSETS="$(go run sigs.k8s.io/controller-runtime/tools/setup-envtest@v0.25.3 use 1.35.x -p path)"
go test ./...
```

Both use the HelmRelease CRD in `internal/apitest/testdata/`, the one that meky's
flux2 chart (2.19.1) installs.
