package static

import "embed"

// FS holds the pages and their assets.
//
//go:embed *.html favicon.png assets
var FS embed.FS
