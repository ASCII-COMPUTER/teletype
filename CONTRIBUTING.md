# Contributing

Thanks for helping with TELETYPE. It's in early development, so expect things to move.

## Branches

| Branch | What it is |
| --- | --- |
| `next` | Where work lands and gets tested. The default branch; open pull requests against it. |
| `main` | Stable. It only moves when `next` is promoted for a release. |

Work happens on short-lived branches off `next` (`fix/approval-timeout`,
`feat/board-filters`). Open a pull request into `next`; CI must pass before it merges.
Feature pull requests are squash-merged, so the title becomes the commit message. Write
it as a short, plain sentence about what changed.

### Releasing

1. Open a pull request from `next` into `main` and merge it with a merge commit (not a
   squash), so `main` and `next` keep the same history.
2. Tag the merge on `main` and push the tag. The release workflow builds and publishes it:

   ```sh
   git switch main && git pull
   git tag v0.2.0 && git push origin v0.2.0
   ```

A tag with a suffix (`v0.2.0-rc.1`) is published as a prerelease; those can be tagged from
`next` for testers. `teletype update` and the install scripts only follow full releases.

### Hotfixes

Branch from `main`, open the pull request into `main`, release it, then merge `main` back
into `next` so the fix isn't lost on the next promotion.

## Setting up

[README → Development](README.md#development) covers the tools (`mise install`), running
the runtime, web UI, phone and desktop apps, and the tests. Before opening a pull request:

```sh
mise run test     # Go and JavaScript tests (on Windows, see the note in the README)
mise run check    # go vet and typechecks
```

After changing anything in `proto/`, run `mise run gen` and commit the generated code; CI
checks it is current.

## Testing agents

Tests use fake model providers and never call paid APIs. Keep it that way: add a fake for
new behaviour rather than a live call.

## Reporting bugs and security issues

Bugs and ideas go in [issues](https://github.com/ascii-computer/teletype/issues). For
anything security-related, follow [SECURITY.md](SECURITY.md) instead of filing a public
issue.
