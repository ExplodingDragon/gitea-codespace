# Build caching

Remote build caching reuses build results between Codespaces. The administrator
assigns a Cache to the site and enables **Remote build cache** in the environment
template. The setting is off by default and is saved when an instance is created;
later template changes apply to new instances.

## Configure a repository

Repository configurations inherit the template setting. To disable automatic
cache reuse and publishing, add this to `devcontainer.json`:

```json
{
  "customizations": {
    "gitea": {"buildCache": false}
  }
}
```

The value must be a boolean. `true` uses remote build caching when the template
permits it. This controls platform-added BuildKit cache imports and exports and
Feature image reuse and publishing for Dockerfile, Compose, and generated build
stages. Explicit Dev Container `build.cacheFrom`, Compose cache settings, and
build options keep their standard behavior. Public image mirrors and certificate
trust operate independently.

## Sharing and credentials

Build caches are shared by the same user across repositories within a Gitea site.
Matching Feature build inputs reuse completed images; BuildKit cache references
are separate by repository and build configuration. This improves reuse without
one repository overwriting another's build-layer cache.

Enable caching for trusted repository code: the template grants access to the
user's cache, including private build outputs. The repository setting controls
automatic use, while access permissions come from the template.

Platform Git credentials, SSH keys, and instance secrets are supplied at runtime,
so reusing an image still uses the current instance's credentials. Use BuildKit
secret mounts for build credentials to keep them out of image layers. Changing
a build secret alone does not invalidate cached layers; use explicit dependency
versions when outputs depend on private resources.

## Stop and resume

Disabling remote caching preserves local Docker data in the instance PVC. Stop
and resume use that data, so they work independently of the remote cache;
lifecycle commands can still need network access. Each PVC retains its own local
images. Existing remote data follows the operator's
[cache maintenance policy](../charts/gitea-codespace/README.md#cache-maintenance).
