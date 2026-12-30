# CLAUDE.md

Copper's add-on packages: the Go module `github.com/gocopper/pkg`. Apps import the packages they
want. The toolkit they build on is the sibling repo `copper`; `cli`'s templates use `inertia` and
`vitejs` in every new app with pages. It is a library, with no app of its own to run.

```lifecycle
vcs: jj
main: main
check: ./scripts/check.sh
merge: ./scripts/merge.sh
github: gocopper/pkg
merge_method: squash
```

## Layout

One folder per package, and no package at the root.

- `inertia`: renders React pages through Inertia, with shared, flash, merge and deferred props.
- `vitejs`: the `viteAssets` template function: Vite's dev server, or the built files.
- `cmailer`: the `Mailer` interface, with AWS SES and log versions.
- `cpubsub`: the `PubSub` interface, with in-process and Redis versions.
- `cjobs`: background jobs kept in the app's Postgres, shared by its copies. Apps copy its
  `migration.sql` into their own migrations.
- `cprometheus`: a router that serves the metrics page. Off by default.
- `cauth`: users, sessions and sign-in. Experimental and undocumented. `cauth/cauthtest`: its test
  helper, which doesn't compile.
- `crandom`, `cvars`: random codes and strings; pointers to values.

## Build and test

- `./scripts/check.sh` builds, vets and tests. One package: `go test ./cmailer/...`.
- `./scripts/seen-build.sh` reads which commit is on GitHub's main and writes it to `build/`, which
  it keeps out of git. It publishes nothing.
- `go build ./...` and `go test ./...` fail on main: `cauth/cauthtest` calls old copper functions.
  The check leaves it out and only compiles `cauth`. A new package is picked up by itself.
- Most packages have no tests, so also try a change in a scratch app: make one with `copper create`
  in a temporary folder, then add `replace github.com/gocopper/pkg => <this folder>` to its `go.mod`.
- `make lint` doesn't work with golangci-lint 2: `.golangci.yaml` is in the version 1 format.
- `make test` writes its coverage to one file in `/tmp`, so don't run two at once.

## Rules a change must keep

- Exported names are public API. Changing `inertia` or `vitejs` can also need `cli`'s templates
  changed, and any package a page in `docs`.
- There are no releases: apps get the newest commit on GitHub's `main`, so a push there reaches
  every new app.
- Everything is one module: a dependency added for one package is added to every app's module graph.
  Prefer what `go.mod` already has.
- `go.mod` says Go 1.22. Raising it, or the copper version, raises it for every app.
- Dependencies come in through constructors, gathered in the package's `wire.go`; no global state.
- A package with settings reads its own config table through `LoadConfig`, with defaults that work.
- Offer a swappable backend as an interface with one constructor for each version.
- Wrap errors with `cerrors.New(err, "failed to ...", tags)`. Log through `clogger.Logger`.
- Start background work with `Lifecycle.Go` and stop it on `Lifecycle.Shutdown()`.
- Use the database through `csql.Querier`. Transactions travel in the context.
- Tests are external (`package x_test`) and call `t.Parallel()`.
