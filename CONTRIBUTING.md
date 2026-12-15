# Contributing

## Build and test

stalewatch is macOS-only. You need Go (the version in `go.mod`) and the Xcode
Command Line Tools, because the delivery probe uses CoreServices through cgo.

```
make            # ./bin/stalewatch
make check      # gofmt check, go vet, go test ./...
make universal  # ./dist/stalewatch, arm64 + x86_64 via lipo
```

Run `make check` before sending a change. To try the daemon without touching
your real install, point `HOME` at a scratch directory:

```
HOME=/tmp/sw-home ./bin/stalewatch install --skip-launchctl
HOME=/tmp/sw-home ./bin/stalewatch daemon      # foreground; Ctrl-C to stop
HOME=/tmp/sw-home ./bin/stalewatch doctor
```

## Code style

- Flat, explicit code. Small functions, linear control flow, state passed as
  arguments. No globals, no clever abstractions, no helper layers used once.
- Generous comments. Each file starts by saying where it fits in the overall
  flow; comments explain current behaviour and non-obvious invariants. When you
  change code, update the comments near it.
- Structured (JSON) logs at boundaries; explicit, informative errors.
- Everything configurable lives in `config.json`, not in code.

## Tests

- Deterministic, table-driven, about observable behaviour.
- No test may run real system tools (`sudo`, `killall`, `launchctl`, `top`,
  `log`, `ps`), touch the real home directory or open real FSEvents streams.
  Commands go through an injected runner; paths come from `t.TempDir()`.
- Fixtures (captured `log show`, `top`, `ps` output, settings files) must be
  sanitised before they are committed: replace user names with `user`, home
  directories with `/Users/user`, project and company names with generic ones
  (`project`, `project.feature-branch`), and remove host names, serial numbers,
  email addresses and tokens.
