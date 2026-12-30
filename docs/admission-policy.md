# Admission policy

The policy is required unless tagnudge runs with `--dry-run`. RBAC cannot limit
`patch` to a field, so tagnudge's ServiceAccount could otherwise rewrite any
HelmRelease's chart or values, which amounts to cluster-admin.

`deploy/admission-policy.yaml` is a
[ValidatingAdmissionPolicy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)
(Kubernetes 1.30+) that lets that account write one thing: tagnudge's own patch
list in `spec.postRenderers`, on a release that is already opted in. Apply it
before `deploy/tagnudge.yaml`, which grants the patch right.

It applies to `system:serviceaccount:tagnudge:tagnudge` and to
`helm.toolkit.fluxcd.io/v2` only, so change it along with the ServiceAccount or
`--helmrelease-version`.

## What a stolen token can still do

- Roll the pods of opted-in releases as often as it likes (each one a Helm
  upgrade, hooks included).
- Hold back their nudges by writing a stale hash or leaving out a workload.
- Read every pod and HelmRelease spec, inline values included.

It cannot forge `managedFields`. Server-side apply deletes a field when its
recorded owner stops sending it, so a forged entry could make someone else's next
apply delete `spec.values`, or make every later nudge conflict. Other managers'
entries must stay as they are, and tagnudge gets only the entry its own apply
records.

Three small edits remain possible. It can drop its own entry or change that
entry's time (the tests check that the next nudge still works), and it can round
an integer above 2^53 in `values` to the nearest float.
