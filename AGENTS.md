# AGENTS.md

Notes for automated agents working in this repo. Keep it short; add only non-obvious things that have bitten us.

## This is a multi-module repo

`go.mod` files live in several places, not just the root:

- **App modules** (`APP_MODULE_DIRS` in the Makefile): `.`, `webapi`, `localcredmon`.
- **`examples/*`** and other test clients each have their own module too.

The sub-modules `replace github.com/htcondor/golang-htcondor => ../`, so they build against the **local** root. That means:

> **After changing any dependency (e.g. bumping `github.com/htcondor/cedar`), a root-only edit is not enough.** Every module that replaces the root must be re-tidied to the same version, or the `webapi` jupyter-helper build and the CI **Tidy check** fail.

Do **not** hand-loop `go mod tidy`. Use the Makefile:

```sh
make tidy-all     # go mod tidy in EVERY module (app + examples + test clients)
make tidy-check   # exactly what CI runs; fails if any go.mod/go.sum is not tidy
make tidy         # app modules only (., webapi, localcredmon)
```

Always run `make tidy-all` after a dependency bump and commit the resulting `go.mod`/`go.sum` changes across all modules.

## Build / lint / test use `GOWORK=off`

CI (and the Makefile targets) run with `GOWORK=off` so each module resolves its own `go.mod`. A local `go.work` may point at sibling checkouts (e.g. a local `../golang-cedar` on a feature branch) — handy for cross-repo work, but it can make the IDE and a bare `go build` disagree with CI. When verifying a change the way CI will see it, prefix with `GOWORK=off`.

## Lint

`make lint` runs `golangci-lint` per module with `GOWORK=off`. The root package (`.`) is large: linting it locally can take many minutes cold, while CI's `Lint (.)` job finishes in ~20s with a warm cache. Prefer letting CI lint the root package rather than blocking on a slow local run; lint the smaller sub-packages/modules locally for fast feedback.

## A setting is documented in more than one place, on purpose

`webapi/knobs/knobs.yaml` is the only place a setting's *name* may be
spelled, and `make knobs` generates the full reference into the marked
region of `docs/operator/config.md`. But that reference is not the only
page that describes a setting: the operator pages carry their own rows
for the settings they are about, so somebody reading about identity
mapping or branding sees the knobs without leaving the page. **That
duplication is intended. Do not delete a page's table to remove it.**

The cost is that the copies can drift, and only the `config.md` one is
regenerated. `TestNoKnobIsDocumentedTwice` does not help: it reads
`docs/operator/config.md` and no other page.

So when you add, rename, retype, or change the default or the meaning of
a setting, **grep the whole docs tree for it and update every copy in
the same commit**:

```sh
grep -rn 'HTTP_API_YOUR_SETTING' docs/
```

Check each hit against what you changed — the default, the unit, whether
a bad value warns or refuses to start, and what unset does. A row that
still says `5m` after you changed the default is worse than no row,
because a reader who lands on that page has no reason to doubt it.

Prefer linking the name in a page's table to its reference entry, so the
fuller entry is one click away:

```markdown
| [`HTTP_API_IDENTITY_MAP_TTL`](config.md#http_api_identity_map_ttl) | ... |
```

`docs/operator/placement.md` is the pattern. `make docs-check` validates
those anchors against the target page's headings, so a typo in one fails
the build rather than rotting quietly.

## A picture in the documentation is generated, not pasted

`docs/images/` is SVG lifted out of the running app by
`webapi/frontend/e2e/docsimages.smoke.spec.ts`, never a screenshot
dropped in by hand. Do not hand-edit a file in there: redraw it with
`make docs-images`, and change the component or its smoke fixture if the
picture is wrong.

Adding one means four things, not one: a case in that spec, the file,
an entry in `packaging/nfpm.yaml`, and **hand-written alt text** in the
Markdown. See `docs/README.md` for why it is SVG and how the site gets
hold of it.
