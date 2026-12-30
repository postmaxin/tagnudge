# Registries

tagnudge looks each tag up on the image's own registry, anonymously unless it has
credentials for it. It sweeps the whole cluster, so it contacts the registry of
every floating tag in it, opted in or not.

## Credentials

Only registries that refuse anonymous reads need them. Without them the lookup
fails, and releases that follow such an image are skipped.

tagnudge reads a docker `config.json` from the directory in `DOCKER_CONFIG`; it
does not use workloads' `imagePullSecrets`. The example Deployment mounts the
optional Secret `tagnudge-registry` there. Create it with a read-only account:

```
kubectl create namespace tagnudge --dry-run=client -o yaml | kubectl apply -f -
read -rs REGISTRY_PASSWORD
kubectl -n tagnudge create secret docker-registry tagnudge-registry \
  --docker-server=registry.example.com --docker-username=USER \
  --docker-password="$REGISTRY_PASSWORD"
unset REGISTRY_PASSWORD
```

For Docker Hub, the server is `https://index.docker.io/v1/`.

If the tagnudge image itself is in a private registry, the Deployment also needs
`imagePullSecrets`, unless your nodes can already pull from it.

## Mirror

`--mirror HOST` looks up `X/repo:tag` as `HOST/X/repo:tag` for the registries
`X` in `--mirrored-registries` (default `docker.io`, `ghcr.io`, `quay.io`,
`registry.k8s.io`, `nvcr.io`). Use it if your nodes pull those images through a
pull-through cache with that path layout, and keep the list in step with what
the cache serves.

A cache that fetches on demand may download the whole image, for every platform,
when tagnudge asks for its tag. The first sweep then counts against Docker Hub's
pull limit for every uncached image in the cluster. Lookups without `--mirror` are
manifest `HEAD` requests and download no image.

Set it if an opted-in release follows an upstream tag that your nodes pull through
the cache: the cache may serve the old digest for a while, and pods rolled in that
time would stay on it.

There is no fallback to the upstream: if the mirror cannot answer, the tag counts
as unresolved and releases that depend on it are skipped. Other registries are
contacted directly.

## Transport

Registries are contacted over HTTPS. The library tagnudge uses
(go-containerregistry) picks plain HTTP by itself only for registry names that
are an RFC1918 address literal, `localhost` or `*.local`. List other plain-HTTP
registries in `--insecure-registries`; credentials for them travel unencrypted.

Each tag lookup has its own timeout (`--resolve-timeout`, default 30s), so a hung
registry fails only that tag, and releases that depend on it are skipped for that
sweep.
