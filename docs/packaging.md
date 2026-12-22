# Packaging

The repository builds a container image for jobs and release archives for people. Both are local builds. Nothing here publishes, and [the operator decides](#decisions-before-the-first-release) where and under which names to.

| | Image | Release archives |
|---|---|---|
| Build | `podman build -t localhost/rebasebot -f packaging/Containerfile .` | `hack/release.sh <empty dir>` |
| Platforms | linux/amd64, linux/arm64 | Linux and macOS, each on amd64 and arm64 |
| Programs | `rebasebot`, `rebasebot-notify-slack` | the same, and `rebasebot-convert` |

`rebasebot-convert` stays out of the image. A person runs it once per Python job, beside that job's files, and it goes away when the last job has moved. No sync calls it.

## Version

`rebasebot version`, or `--version` on any of the programs, prints the release, commit and Go version. Go records all three when it builds from a clone, so no build flags are needed. On a commit tagged `v1.2.3` the release is `v1.2.3`. On any other commit Go makes one from the last tag, the commit time and the commit. A linked worktree or a source archive has no commit to record, so `hack/build.sh` and the image build refuse one.

## The image

Repositories' `regenerate`, `refresh`, `verify`, `analyze` and `triage` commands run in the image, so it carries what they usually call. The base is UBI 9 minimal, pinned by digest. The [survey of consumers](design/research/consumers-and-needs.md) and the programs their hooks call decide the rest.

| Content | Why |
|---|---|
| Git, one pinned version | Merges follow Git's version. rebasebot needs 2.49 or later and refuses less. |
| Go, pinned by version and checksum | Most hooks run `go mod tidy` or generators. A repository that asks for a newer Go gets it through Go's own toolchain download, if the job has network access. |
| gcc, gpgme headers, pkg-config | Go packages that use C, such as `containers/image`, fail `go vet` without them. `go test -race` needs gcc too. |
| make, jq, curl, tar, gzip, unzip, diff, patch, which | Makefiles and hook scripts call them. |
| Python 3 | One OADP hook in most of its configurations and the [example analyzer](examples/shared-files) use it. |

**podman and docker are left out.** podman cannot unpack an ordinary image as an arbitrary user in an unprivileged container, which is how most jobs run. None of the surveyed hooks and make targets calls it. The one surveyed job with nested podman already builds its own image on a base prepared for that, and can add the release binaries to it.

**npm is left out.** One surveyed repository uses it.

### Add a tool

```dockerfile
FROM <the rebasebot image>
USER 0
RUN microdnf -y module enable nodejs:22 \
    && microdnf -y --setopt=install_weak_deps=0 install npm \
    && microdnf clean all
USER 1001
```

An image with a toolchain of its own needs only the static `rebasebot` binary and Git 2.49 or later.

### Users and directories

The image runs as user 1001 in group 0, or as any user and group the host picks, as OpenShift does. `/working`, the working directory, and the home directory `/home/rebasebot` are writable by all. With a read-only root, mount something writable on both and on `/tmp`, and let programs run from `/tmp`, where Go builds its tests.

The job sets the Git identity with `git config`, in the clone or with `--global`, or with `GIT_COMMITTER_NAME` and `GIT_COMMITTER_EMAIL`. rebasebot commits under it, and so do repository commands that run `git commit`. Git refuses a repository that belongs to someone else, so clone inside the container, or mount a clone the container's user owns. With rootless podman, that takes `--userns keep-id --user "$(id -u)"`.

`hack/try-image.sh <image>` shows this at work. It runs as a random user without capabilities, network or a writable root, makes a fork whose commands use make, Go and Python, syncs it, publishes to a [local forge](design/design.md#5-a-fresh-general-purpose-rebasebot-in-go) and verifies the result.

### Update a pin

- **Base image:** take the digest of the manifest list, not of one platform. UBI is rebuilt for security fixes, so do this regularly.

  ```sh
  curl -fsSI -H 'Accept: application/vnd.docker.distribution.manifest.list.v2+json' \
      https://registry.access.redhat.com/v2/ubi9/ubi-minimal/manifests/latest | grep -i digest
  ```
- **Git:** change `GIT_VERSION`, run the tests with that Git and replay the [corpus](../hack/replay-corpus/README.md). The build fails if UBI no longer offers the pinned version.
- **Go:** change `GO_VERSION` and both checksums, from <https://go.dev/dl/?mode=json>. `hack/release.sh` reads the same version.

The other packages follow UBI's current versions, so two image builds can differ in them. The programs in the image match the release archives byte for byte.

## Release archives

`hack/release.sh <empty dir>` clones the current commit, so uncommitted changes stay out, and writes an archive for each platform and `SHA256SUMS`. An archive holds the three programs and, under `licenses/`, the licence files of rebasebot, Go and every module compiled in. The programs are static and need only Git.

The same commit gives the same bytes on any machine. To check, build it a second time elsewhere and compare the two `SHA256SUMS`. The script needs any Go from 1.21. Go downloads the pinned toolchain, which also writes the archives, and checks it against the Go checksum database.

## What a publishing step has to do

1. Start from a fresh clone, with its tags, of a reviewed commit that carries the release tag. Use `v0` or `v1` tags. Go ignores a `v2` tag until the module path ends in `/v2`.
2. Run gofmt, `go vet` and the race tests on that commit.
3. Run `hack/release.sh` on two machines and compare `SHA256SUMS`. Sign that file, then upload it with the archives.
4. Build the image for each platform, natively or under emulation, and run `hack/try-image.sh` on each.
5. Scan the images and record their contents. Set the image's version, revision and source labels, which the build leaves empty or unset.
6. Push the platform images and one manifest list for the release tag. Never move a release tag, and have jobs pin the digest.
7. Hold registry and signing credentials only in this step. Never run it for a pull request.

## Decisions before the first release

- **Registry and image name.** It has to differ from the Python image's, whose flags are incompatible and which jobs pull as `latest`. The OpenShift CI configuration for `openshift-eng/rebasebot` builds `Containerfile` at the root of `main` and promotes it to `ci/rebasebot:latest`. The Go image's file is in `packaging/` so that such a build fails instead of replacing the image under those jobs. Change that configuration before the Go tree reaches that branch.
- **OADP's image.** Its script builds the tip of the same `main` as a Python package, so it has to pin a Python commit first.
- **Platforms.** UBI also has ppc64le and s390x. No surveyed job uses them, and each needs a pinned Go checksum.
- **Moving tags.** Whether to offer `latest` or `v1` beside release tags. A moving tag brings a new Git version, and so other merges, without a commit in the consumer.
- **Signing and provenance.** Which key or identity signs, and where its public half is. macOS programs are not notarized, so a downloaded one needs the user's approval.
- **Rebuild schedule.** Who updates the base image for security fixes, and how often.
