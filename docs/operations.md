# Operations

## What tagnudge does

- **Sweeps everything.** It lists the images of every Deployment, StatefulSet and
  DaemonSet in the cluster, opted in or not, resolves each tag's digest with a
  manifest `HEAD`, and reports staleness as metrics. Images pinned by digest are
  skipped.
- **Acts narrowly.** Only HelmReleases annotated
  `tagnudge.crackerjack.im/enabled: "true"` are nudged. Every floating tag in
  such a release is followed, unless `tagnudge.crackerjack.im/images` narrows
  that to a comma-separated list of registry hosts or repository prefixes, e.g.
  `registry.example.com,docker.io/library/postgres`. Write Docker Hub names in
  full, as there: a bare `postgres` is not expanded. A blank annotation matches
  nothing. An opted-in release with no tag to follow is logged and counted as
  `skipped_no_images`.
- **Nudges** with a server-side apply (field manager `tagnudge`, no force) of a
  `spec.postRenderers[].kustomize.patches` entry that adds the pod-template
  annotation `tagnudge.crackerjack.im/digests: <hash>`. The hash is derived from
  the current digests, so re-asserting it every sweep does not roll pods. An
  apply conflict means the release owns its own `postRenderers`; it is reported,
  not forced.

The first sweep after opting a release in rolls its pods once, since the
annotation did not exist before.

## When a release is left alone

`imagePullPolicy: Always` is required on every followed container. With
`IfNotPresent` (the default for tags other than `latest`), a rolled pod on a node
that has the old image keeps running it, and nothing retries. Such a release is
not nudged: the reason is logged each sweep and counted as
`skipped_pull_policy`. To leave that container out instead, set the `images`
annotation so that it does not match its image.

A release is also skipped for a sweep if any image name in it cannot be parsed, a
followed tag cannot be looked up, or if it has same-kind, same-name workloads in several namespaces
(the patch cannot tell them apart).

## Endpoints and dry run

`/metrics`, `/healthz`, and `/readyz`, which fails until a sweep has succeeded,
and again if none has in 3 intervals. `--dry-run` sends server-side dry-run
applies, so conflicts and validation errors show up without changing anything.
A change that would happen is logged, not counted.

## Metrics

| Metric (`tagnudge_` prefix) | Meaning |
|---|---|
| `image_outdated` | Pods run another digest than the tag has now. Absent if no pod reports a registry digest |
| `image_tag_digest_since_timestamp_seconds` | When tagnudge first saw the tag at its current digest |
| `image_resolve_failed` | The tag could not be looked up in the last sweep |
| `images_tracked` | Distinct floating tags in the last sweep |
| `nudge_total{result}` | Each pass per release, no-ops included: `applied`, `conflict`, `error`, `skipped`, `skipped_pull_policy`, `skipped_no_images` |
| `nudge_changes_total` | Applies that changed a hash (never in `--dry-run`), also logged as "tagnudge changed release" |
| `last_sweep_timestamp_seconds` | Time of the last sweep that could list workloads and HelmReleases |
| `sweep_failures_total` | Sweeps that could not list workloads or HelmReleases |

An image counts as outdated when a digest any of its pods reports differs from
the tag's manifest digest (the index digest for multi-arch tags, which is what
containerd records for tag pulls). When they differ, both manifests are fetched and compared: a push that
changed only attestations (same image configs) is not outdated. The answer is
kept in memory, so after a restart such a workload can show as outdated again if
the registry has already garbage collected the older manifest.

## When the new image is broken

tagnudge upgrades a release whenever its tag moves, including to a broken image.
It does so once per digest and does not watch the result: `image_outdated` is 0
while the broken image runs, because the tag still points at it. Alert on the
HelmRelease not being Ready instead.

What helm-controller does next depends on the release's `spec.upgrade`. In a test
with helm-controller 1.7.1, `strategy.name: RetryOnFailure` and an image that
exits at once:

- The upgrade failed at its timeout, and helm-controller tried again every 5
  minutes. The retries did not roll the pods.
- Pushing a good image fixed it with no other step. The good pod was ready about
  a minute after the push. The release was Ready again only about 5 minutes later,
  at the next retry.

With `spec.upgrade.remediation.retries` set, helm-controller may instead repeat
the failing upgrade and roll the pods each time; with `-1` there is no limit. Keep
`retries` small (or unset) on opted-in releases. That has not been tested.

A Deployment with `strategy: RollingUpdate` normally keeps its old pods until the
new ones are ready. With `Recreate`, a broken image is an outage.

## Opting out

Removing `tagnudge.crackerjack.im/enabled` only stops further nudges. The
`postRenderers` entry and its hash stay on the release, and re-applying a
manifest without `postRenderers` keeps them. To remove them, after removing the
annotation (and only if the release has no `postRenderers` of its own):

```
kubectl -n NAMESPACE patch helmrelease NAME --type=json \
  -p='[{"op":"remove","path":"/spec/postRenderers"}]'
```

The pods roll once, when the pod-template annotation goes.

## Troubleshooting

**Every nudge of one release fails with `result="error"`, and the log says
"managedFields may only gain tagnudge's own server-side apply entry".** The
release probably has no `managedFields` at all. The API server then adds an entry
named `before-first-apply` for everything already in the release, and the
admission policy does not let tagnudge add that. List the opted-in releases in
that state with:

```
kubectl get hr -A -o json --show-managed-fields \
  | jq -r '.items[] | select((.metadata.managedFields | length == 0)
      and .metadata.annotations["tagnudge.crackerjack.im/enabled"] == "true")
      | .metadata.namespace + "/" + .metadata.name'
```

One server-side apply by an admin fixes the release for good. Send it to the API
directly, as below. On a release that is already opted in, it restates the opt-in
annotation and changes nothing else. Use it only on those: on any other release
it sets the annotation, which opts the release in, and with a mistyped name it
would create a new, empty HelmRelease. The first line stops in both cases:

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
`kubectl apply` still removes it when it leaves the manifest; a server-side apply
by another manager would not, so opt out by deleting the annotation by hand
there.
