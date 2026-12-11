# Documentation

Three guides, by audience. Each directory is one guide; `nav.json` is
generated from the tree and is what a renderer reads.

| Guide | For | Start at |
| --- | --- | --- |
| [User guide](user/) | Submitting and watching jobs through this access point | [user/index.md](user/index.md) |
| [Operator guide](operator/) | Running the server for a site | [operator/index.md](operator/index.md) |
| [Developer and API reference](developer/) | Calling the Go library or the REST API | [developer/library.md](developer/library.md) |

Every page carries front matter — `title`, `audience`, `order` — which
`internal/docsmeta` turns into `nav.json`. `go test ./internal/docsmeta`
checks that the front matter is well-formed, that the ordering is
unambiguous, that every relative link and anchor resolves, and that
`nav.json` matches the tree.

Regenerate the manifest with `make docs-nav`.

## Naming the access point in an example

An example that needs a URL writes `https://ap.example.edu`, and a page
that needs the host on its own derives it in the shell
(`"${AP#https://}"`) rather than writing the hostname again.

The URL form is a placeholder on disk, on GitHub and in the installed
copy, and is **not** a placeholder in the web console: `DocsCode`
replaces it with the origin that served the page, so a reader can copy
a command and run it. That is why the spelling matters. A bare
`ap.example.edu` is left alone on purpose: the SSH and SFTP gateway may
run somewhere else entirely, and naming the console's hostname there
would be a confident wrong answer.

The gateway's address is `$GATEWAY` and `$GATEWAY_PORT` in a command.
For a reader signed in to the console, `DocsCode` asks the access point
for the address and, when the operator has configured one, writes it in
place of both variables inside code blocks. That is the only runtime
request a documentation page makes, and only a page whose commands use
the gateway makes it.

## Shell examples

A user-guide page that runs commands opens with the block that
[Getting a token](user/tokens.md) explains: it sets `AP`, signs in, and
defines `apcurl`, which is `curl` with the token attached. A page that
reaches the SSH gateway follows it with the block from
[Shell access over SSH](user/ssh.md) that sets `GATEWAY` and
`GATEWAY_PORT`. Copy both verbatim, so a reader can start on any page
and paste them again without harm. A value that belongs to the reader,
such as a job's cluster id, goes in a variable the page's own commands
set (`CLUSTER=$(... | jq -r .cluster_id)`).

No example puts a token on a command line, where `ps` shows it to every
user on the machine: send the header as
`-H @<(printf 'Authorization: Bearer %s\n' "$TOKEN")`, or use `apcurl`.

`go test ./internal/docsmeta` checks both: that the first block on a
user page to use `$AP`, `apcurl` or `$GATEWAY` is the shared block
that defines it, and that no fenced block anywhere passes an
`Authorization` header as an argument.

## Pictures

`images/` holds the pictures the pages reference, as **SVG**, and they
are not drawn by hand: they are lifted out of the running app by
`webapi/frontend/e2e/docsimages.smoke.spec.ts`, which draws the panel
against the frozen smoke fixtures and serialises its `<svg>` with the
styling inlined.

SVG rather than a screenshot because these panels draw SVG already, so
the picture can be lifted instead of photographed. The workflow graph is
3.5 KB where the same panel as a PNG is 25-100 KB; it stays sharp at any
size, which matters where the pages are rendered to PDF; and a change to
it reviews as a diff rather than as "binary file changed".

A page references one by a relative path — `../images/workflow-graph.svg`
— which resolves on disk, on GitHub, in the installed package and on the
site. The site serves it because `npm run prebuild` copies `images/` into
the app's `public/docs/images/`; `docs.smoke.spec.ts` fails if that stops
working. A new picture also has to be added to `packaging/nfpm.yaml`, or
the installed copy has a broken image in it.

Redraw them with `make docs-images` (the export has to be built and
served first; the target prints how). Regenerating is deliberate — at
release time, say — and never gates a merge. The spec still runs on
every CI build, where it checks that the drawing renders without
rewriting the file.

**Alt text is written by hand, always.** A picture whose alt text is
"workflow graph" is dead weight to a reader who cannot see it.
