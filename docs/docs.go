// Package docs holds MachineFriends' documentation, embedded so the REPL's
// guide mode can read it.
package docs

import "embed"

//go:embed *.md
var FS embed.FS
