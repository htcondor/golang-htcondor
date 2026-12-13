// Package docs embeds the user, operator and developer guides, so a
// server can serve them without the installed copy under
// /usr/share/doc. nav.json is the index: each page's path in FS, the
// URL the web console serves it at, its title and its audience.
package docs

import "embed"

// FS holds nav.json and every guide page, at the paths nav.json names.
//
//go:embed nav.json user/*.md operator/*.md developer/*.md
var FS embed.FS
