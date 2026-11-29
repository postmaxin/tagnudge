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
  prefixes or image repositories).
- **Nudge.** Server-side apply (field manager `tagnudge`, no force) of a
  `spec.postRenderers[].kustomize.patches` entry that adds the pod-template
  annotation `tagnudge.crackerjack.im/digests: <hash>`. The hash is derived
  from the current digests, so re-asserting every sweep does not roll pods.
  An SSA conflict means the release owns its own `postRenderers`; it is
  reported, not forced.

Design: `docs/superpowers/specs/2026-11-13-meky-ci-design.md` in
postmaxin/network.
