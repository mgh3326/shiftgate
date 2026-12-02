# Releasing shiftgate

## Cut a release

1. Merge the change to `main`.
2. Fetch `main` so that `origin/main` is the merge commit, then tag it and
   push the tag:
   ```sh
   git fetch origin main
   git tag vMAJOR.MINOR.PATCH origin/main
   git push origin vMAJOR.MINOR.PATCH
   ```
3. `.github/workflows/release.yml` builds CGO-disabled (`CGO_ENABLED=0`, `-trimpath`) binaries named `shiftgate-<os>-<arch>`. It builds four targets: linux/amd64,
   linux/arm64, darwin/amd64 and darwin/arm64. It stamps the tag as the
   version and writes `SHA256SUMS`. It checks that `shiftgate version`
   prints the tag. It runs the tests. Then it publishes the GitHub Release
   with `GITHUB_TOKEN`.

Pushing a test tag `v0.0.0-<anything>` (for example `v0.0.0-test.1`) runs
the same build and checks on a real tag and publishes nothing.

Every pull request runs the same build and checks for the dry-run tag
`v0.0.0-dryrun.<run>`, and publishes nothing. To run the same check locally:

```sh
sh scripts/build-release.sh v0.0.0-dryrun.1 dist/release
sh scripts/verify-release.sh v0.0.0-dryrun.1 dist/release
```

A tag with a `-suffix` (`v1.2.3-rc.1`) builds the same way and is published
as a *pre-release*. Hosts that follow `latest` skip pre-releases. Pin the tag
on a host to try it there.

## How hosts get it

No workflow connects to a host. A host with the self-follow units (README,
Self-follow) checks the latest published release itself, every 15 minutes.
`shiftgate follow shiftgate` checks the release, its required commit statuses
and the asset checksum before it replaces the binary, and it runs the
`preflight` hook on the candidate first. It keeps the previous copies (`keep`)
for `rollback`. A host without the timer keeps its binary until someone runs
`shiftgate deploy shiftgate --release vX.Y.Z` on it.

## Pin, hold, roll back

Each host is changed on its own. There is no fleet manifest and no fleet-wide
command.

- **Hold:** `shiftgate hold shiftgate --reason TEXT` pauses automatic follow on
  that host. `shiftgate unhold shiftgate` resumes it.
- **Pin a release:** `shiftgate deploy shiftgate --release vX.Y.Z` installs
  that release. Automatic follow still runs afterwards, so hold the host to keep
  it there. Unhold it to return to following the latest release.
- **Roll back one host:** `shiftgate hold shiftgate --reason TEXT`, then
  `shiftgate rollback shiftgate`. The rollback installs the newest kept release.
  The hold stops follow from reinstalling the release that was rolled back.
  Check the result with `shiftgate status shiftgate`. After an install that was
  interrupted, run `shiftgate recover shiftgate`.
- **Roll back the fleet:** repeat the one-host rollback on each host.
