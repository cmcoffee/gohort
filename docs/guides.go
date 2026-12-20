// Package docs carries gohort's guides (docs/*.md) into the binary, so the
// Help page can show them and the gohort_help tool can answer from them. The
// design notes under docs/design are not guides and stay out.
package docs

import "embed"

//go:embed *.md
var Guides embed.FS
