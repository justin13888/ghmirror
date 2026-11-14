# ghmirror

Read-only GitHub mirror: continuously mirrors every repository a GitHub App can
read, keeps history upstream has discarded, and serves it over HTTP as a web
browser and `git clone`.

Under construction. The design is in [docs/spec.md](docs/spec.md).

## Development

Install [mise](https://mise.jdx.dev), then:

```bash
mise install     # pinned toolchain and git hooks
mise run check   # format, lint, tests, coverage, every other gate
```

## License

AGPL-3.0-only. See [LICENSE](LICENSE).
