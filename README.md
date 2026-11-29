# tagnudge

A small controller for the meky k3s cluster. It redeploys Helm releases when
the digest behind a floating image tag moves.

- **Sweeps everything.** It lists the images of every Deployment, StatefulSet
  and DaemonSet, resolves each tag's digest with a manifest HEAD, and reports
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

Design: `docs/superpowers/specs/2026-11-13-meky-ci-design.md` in
postmaxin/network.

## Running

```
tagnudge [--interval 5m] [--listen :8080] [--own-registry oci.crackerjack.net]
         [--insecure-registries host,...] [--helmrelease-version v2]
         [--dry-run] [--kubeconfig path]
```

Endpoints: `/metrics`, `/healthz`, `/readyz` (fails until a sweep has succeeded,
and again if none has in 3 intervals). `--dry-run` sends server-side dry-run
applies, so conflicts and validation errors show up without changing anything.
Example manifests (RBAC, Deployment) are in `deploy/`. Releases opted in should
carry no `postRenderers` of their own.

Metrics: `tagnudge_image_outdated`, `tagnudge_image_tag_digest_since_timestamp_seconds`,
`tagnudge_image_resolve_failed`, `tagnudge_nudge_total{result}`,
`tagnudge_last_sweep_timestamp_seconds`, `tagnudge_sweep_failures_total`,
`tagnudge_images_tracked`.

Notes: an image counts as outdated when the digest its pods report differs from
the tag's manifest digest (the index digest for multi-arch tags, which is what
containerd records for tag pulls; verify on a real node before trusting the
alert). The first sweep after opting a release in rolls its pods once, since
the annotation did not exist before.
