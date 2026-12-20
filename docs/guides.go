// Package docs carries gohort's written help into the binary.
//
// Help holds the articles under docs/help: short, plain-language guides for
// the people using gohort, one task each, listed on the Help page by topic.
// Guides holds docs/*.md, the reference for whoever runs gohort, which the
// Help page lists for administrators only. The design notes under
// docs/design are neither and stay out.
package docs

import "embed"

//go:embed *.md
var Guides embed.FS

//go:embed help/*.md
var Help embed.FS
